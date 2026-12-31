package sourcerewind_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/sourcerewind"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

func seedProjectRoot(t *testing.T, handle db.Handle, projectID, rootID, rootDir string) {
	t.Helper()
	testdbseed.InsertProject(t, handle, projectID)
	_, err := handle.ExecContext(t.Context(), `
		INSERT INTO project_roots (id, project_id, path, label, is_primary, added_at, kind)
		VALUES (?, ?, ?, 'root', 1, ?, 'attached')
	`, rootID, projectID, rootDir, timelayout.Format(time.Now().UTC()))
	testutil.FailErr(t, "insert project root", err)
}

func seedFileHistory(t *testing.T, handle db.Handle, ledger *sourceledger.Store, projectID, rootID, rootDir, relPath string, content []byte) string {
	t.Helper()
	testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(rootDir, filepath.FromSlash(relPath)), content, 0o644))
	testutil.FailErr(t, "seed history", ledger.Record(t.Context(), sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: rootID, Path: relPath},
		ProjectID:      projectID,
		BranchID:       sourcebranch.Trunk,
		Op:             api.SourceChangeOpCreate,
		Origin:         api.SourceChangeOriginUser,
		OperationID:    uuid.NewString(),
		After:          content,
		AfterSHA256:    textfile.SHA256(content),
	}))
	var fileID string
	err := handle.QueryRowContext(
		t.Context(),
		`SELECT file_id FROM source_effects WHERE project_id = ? AND path = ? LIMIT 1`,
		projectID, relPath,
	).Scan(&fileID)
	testutil.FailErr(t, "read seeded file_id", err)
	return fileID
}

type recoveryFixture struct {
	handle    db.Handle
	ledger    *sourceledger.Store
	mutations *projectsource.SourceMutationService
	service   *sourcerewind.Service
	proj      *project.Project
	rootDir   string
	op        *sourcerewind.Operation
}

func newRecoveryFixture(t *testing.T) *recoveryFixture {
	t.Helper()
	rootDir := t.TempDir()
	handle := testdbfixture.Open(t, "sourcerewind.db")
	projectID := "proj-" + uuid.NewString()
	rootID := "root-" + uuid.NewString()
	seedProjectRoot(t, handle, projectID, rootID, rootDir)

	ledger := sourceledger.New(handle, filepath.Join(t.TempDir(), "source-content"), sourceledger.Timing{})
	mutations := projectsource.NewSourceMutationService(handle, ledger)
	proj := &project.Project{
		ID:           projectID,
		SourceBranch: sourcebranch.Trunk,
		Roots: []project.Root{
			{ID: rootID, ProjectID: projectID, Path: rootDir, IsPrimary: true},
		},
	}

	files := []struct {
		name     string
		expected []byte
		target   []byte
	}{
		{name: "alpha.txt", expected: []byte("alpha-after-agent\n"), target: []byte("alpha-before-agent\n")},
		{name: "beta.txt", expected: []byte("beta-after-agent\n"), target: []byte("beta-before-agent\n")},
	}
	op := &sourcerewind.Operation{
		AttemptID:   uuid.NewString(),
		ProjectID:   projectID,
		WorkspaceID: proj.WorkspaceID(),
		Phase:       sourcerewind.PhasePrepared,
	}
	for _, f := range files {
		fileID := seedFileHistory(t, handle, ledger, projectID, rootID, rootDir, f.name, f.expected)
		op.Files = append(op.Files, sourcerewind.File{
			RewindFile: sourceledger.RewindFile{
				FileID:   fileID,
				BranchID: sourcebranch.Trunk,
				Expected: sourceledger.RestorableVersion{
					RootID:  rootID,
					Path:    f.name,
					State:   api.SourceVersionStateContent,
					SHA256:  textfile.SHA256(f.expected),
					Content: f.expected,
				},
				Target: sourceledger.RestorableVersion{
					RootID:  rootID,
					Path:    f.name,
					State:   api.SourceVersionStateContent,
					SHA256:  textfile.SHA256(f.target),
					Content: f.target,
				},
			},
			RootPath:     rootDir,
			AllowedRoots: []string{rootDir},
			Mode:         0o644,
		})
	}

	return &recoveryFixture{
		handle:    handle,
		ledger:    ledger,
		mutations: mutations,
		service:   &sourcerewind.Service{Planner: ledger.Comparisons, Mutations: mutations},
		proj:      proj,
		rootDir:   rootDir,
		op:        op,
	}
}

func (f *recoveryFixture) restart(t *testing.T) *sourcerewind.Service {
	t.Helper()
	restarted := projectsource.NewSourceMutationService(f.handle, f.ledger)
	testutil.FailErr(t, "recover source mutations", restarted.Recover(t.Context()))
	return &sourcerewind.Service{Planner: f.ledger.Comparisons, Mutations: restarted}
}

func (f *recoveryFixture) readDisk(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.rootDir, name))
	testutil.FailErr(t, "read disk file", err)
	return string(raw)
}

func (f *recoveryFixture) countHistory(t *testing.T, path, cause string) int {
	t.Helper()
	var n int
	err := f.handle.QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM source_effects e JOIN source_operations o ON o.id = e.operation_id
		 WHERE o.project_id = ? AND e.path = ? AND o.cause = ?`,
		f.proj.ID, path, cause,
	).Scan(&n)
	testutil.FailErr(t, "count history entries", err)
	return n
}

func marshalOp(t *testing.T, op *sourcerewind.Operation) []byte {
	t.Helper()
	raw, err := json.Marshal(op)
	testutil.FailErr(t, "marshal operation", err)
	return raw
}

func unmarshalOp(t *testing.T, raw []byte) *sourcerewind.Operation {
	t.Helper()
	var op sourcerewind.Operation
	testutil.FailErr(t, "unmarshal operation", json.Unmarshal(raw, &op))
	return &op
}

// TestRecoveryStopsOnEachSideOfEverySave verifies forward and rollback
// recovery when stopping before or after every persisted progress save.
func TestRecoveryStopsOnEachSideOfEverySave(t *testing.T) {
	errStop := errors.New("simulated process stop")

	// Forward Apply makes 6 saves for 2 files:
	// 1: PhaseApplying
	// 2: Pending=true (file 0)
	// 3: Applied=1, Pending=false (after file 0 committed)
	// 4: Pending=true (file 1)
	// 5: Applied=2, Pending=false (after file 1 committed)
	// 6: PhaseFilesApplied
	for stopAt := 1; stopAt <= 6; stopAt++ {
		for _, persistBeforeStop := range []bool{false, true} {
			for _, recoverForward := range []bool{true, false} {
				side := "before"
				if persistBeforeStop {
					side = "after"
				}
				dir := "rollback"
				if recoverForward {
					dir = "forward"
				}
				name := fmt.Sprintf("apply_save_%d_%s_recover_%s", stopAt, side, dir)
				t.Run(name, func(t *testing.T) {
					fix := newRecoveryFixture(t)
					persisted := marshalOp(t, fix.op)
					saves := 0
					stopped := false
					stopSave := func() error {
						if stopped {
							return errStop
						}
						saves++
						if saves == stopAt {
							if persistBeforeStop {
								persisted = marshalOp(t, fix.op)
							}
							stopped = true
							return errStop
						}
						persisted = marshalOp(t, fix.op)
						return nil
					}

					err := fix.service.Apply(t.Context(), fix.proj, fix.op, stopSave)
					if !errors.Is(err, errStop) {
						t.Fatalf("Apply err = %v, want %v", err, errStop)
					}

					recovered := unmarshalOp(t, persisted)
					restarted := fix.restart(t)
					noopSave := func() error {
						persisted = marshalOp(t, recovered)
						return nil
					}

					if recoverForward {
						testutil.FailErr(t, "forward recovery", restarted.Apply(t.Context(), fix.proj, recovered, noopSave))
						if recovered.Phase != sourcerewind.PhaseFilesApplied || recovered.Applied != 2 || recovered.Pending {
							t.Fatalf("recovered forward state = phase=%s applied=%d pending=%v", recovered.Phase, recovered.Applied, recovered.Pending)
						}
						if got := fix.readDisk(t, "alpha.txt"); got != "alpha-before-agent\n" {
							t.Fatalf("alpha.txt = %q, want target bytes", got)
						}
						if got := fix.readDisk(t, "beta.txt"); got != "beta-before-agent\n" {
							t.Fatalf("beta.txt = %q, want target bytes", got)
						}
						for _, path := range []string{"alpha.txt", "beta.txt"} {
							if got := fix.countHistory(t, path, sourceledger.CauseSessionRewind); got != 1 {
								t.Fatalf("%s forward history count = %d, want 1", path, got)
							}
							if got := fix.countHistory(t, path, sourceledger.CauseSessionRewindRollback); got != 0 {
								t.Fatalf("%s rollback history count = %d, want 0", path, got)
							}
						}
						return
					}

					testutil.FailErr(t, "rollback recovery", restarted.Rollback(t.Context(), recovered, noopSave))
					if recovered.Phase != sourcerewind.PhaseRolledBack || recovered.Applied != 0 || recovered.Pending {
						t.Fatalf("recovered rollback state = phase=%s applied=%d pending=%v", recovered.Phase, recovered.Applied, recovered.Pending)
					}
					if got := fix.readDisk(t, "alpha.txt"); got != "alpha-after-agent\n" {
						t.Fatalf("alpha.txt = %q, want expected bytes", got)
					}
					if got := fix.readDisk(t, "beta.txt"); got != "beta-after-agent\n" {
						t.Fatalf("beta.txt = %q, want expected bytes", got)
					}
					for _, path := range []string{"alpha.txt", "beta.txt"} {
						fwd := fix.countHistory(t, path, sourceledger.CauseSessionRewind)
						rev := fix.countHistory(t, path, sourceledger.CauseSessionRewindRollback)
						if fwd > 1 || rev != fwd {
							t.Fatalf("%s history counts forward=%d rollback=%d, want equal and <= 1", path, fwd, rev)
						}
					}
				})
			}
		}
	}

	// Rollback from PhaseFilesApplied makes 4 saves for 2 files:
	// 1: PhaseRollingBack
	// 2: Applied=1 (after file 1 rolled back and committed)
	// 3: Applied=0 (after file 0 rolled back and committed)
	// 4: PhaseRolledBack
	for stopAt := 1; stopAt <= 4; stopAt++ {
		for _, persistBeforeStop := range []bool{false, true} {
			side := "before"
			if persistBeforeStop {
				side = "after"
			}
			name := fmt.Sprintf("rollback_save_%d_%s", stopAt, side)
			t.Run(name, func(t *testing.T) {
				fix := newRecoveryFixture(t)
				persisted := marshalOp(t, fix.op)
				testutil.FailErr(t, "initial apply", fix.service.Apply(t.Context(), fix.proj, fix.op, func() error {
					persisted = marshalOp(t, fix.op)
					return nil
				}))

				saves := 0
				stopped := false
				stopSave := func() error {
					if stopped {
						return errStop
					}
					saves++
					if saves == stopAt {
						if persistBeforeStop {
							persisted = marshalOp(t, fix.op)
						}
						stopped = true
						return errStop
					}
					persisted = marshalOp(t, fix.op)
					return nil
				}

				err := fix.service.Rollback(t.Context(), fix.op, stopSave)
				if !errors.Is(err, errStop) {
					t.Fatalf("Rollback err = %v, want %v", err, errStop)
				}

				recovered := unmarshalOp(t, persisted)
				restarted := fix.restart(t)
				testutil.FailErr(t, "resume rollback", restarted.Rollback(t.Context(), recovered, func() error {
					persisted = marshalOp(t, recovered)
					return nil
				}))

				if recovered.Phase != sourcerewind.PhaseRolledBack || recovered.Applied != 0 || recovered.Pending {
					t.Fatalf("recovered rollback state = phase=%s applied=%d pending=%v", recovered.Phase, recovered.Applied, recovered.Pending)
				}
				if got := fix.readDisk(t, "alpha.txt"); got != "alpha-after-agent\n" {
					t.Fatalf("alpha.txt = %q, want expected bytes", got)
				}
				if got := fix.readDisk(t, "beta.txt"); got != "beta-after-agent\n" {
					t.Fatalf("beta.txt = %q, want expected bytes", got)
				}
				for _, path := range []string{"alpha.txt", "beta.txt"} {
					if got := fix.countHistory(t, path, sourceledger.CauseSessionRewind); got != 1 {
						t.Fatalf("%s forward history count = %d, want 1", path, got)
					}
					if got := fix.countHistory(t, path, sourceledger.CauseSessionRewindRollback); got != 1 {
						t.Fatalf("%s rollback history count = %d, want 1", path, got)
					}
				}
			})
		}
	}
}

// TestRecoveryStopsAndKeepsDivergedFile verifies that recovery refuses to
// advance or overwrite a file whose disk content changed after the receipt.
func TestRecoveryStopsAndKeepsDivergedFile(t *testing.T) {
	errStop := errors.New("simulated stop")

	t.Run("forward_pending_receipt_with_external_edit", func(t *testing.T) {
		fix := newRecoveryFixture(t)
		persisted := marshalOp(t, fix.op)
		saves := 0
		err := fix.service.Apply(t.Context(), fix.proj, fix.op, func() error {
			saves++
			if saves == 3 {
				// Stop right after file 0 committed, before Applied=1 is saved.
				return errStop
			}
			if saves > 3 {
				return errStop
			}
			persisted = marshalOp(t, fix.op)
			return nil
		})
		if !errors.Is(err, errStop) {
			t.Fatalf("Apply err = %v, want %v", err, errStop)
		}

		// Replace file 0 on disk with unrelated user bytes.
		external := "user-modified-after-crash\n"
		testutil.FailErr(t, "write external bytes", os.WriteFile(filepath.Join(fix.rootDir, "alpha.txt"), []byte(external), 0o644))

		restarted := fix.restart(t)
		recoveredFwd := unmarshalOp(t, persisted)
		if err := restarted.Apply(t.Context(), fix.proj, recoveredFwd, func() error { return nil }); err == nil {
			t.Fatal("forward recovery succeeded despite diverged file content")
		}
		if got := fix.readDisk(t, "alpha.txt"); got != external {
			t.Fatalf("forward recovery overwrote diverged file: got %q, want %q", got, external)
		}

		recoveredRev := unmarshalOp(t, persisted)
		if err := restarted.Rollback(t.Context(), recoveredRev, func() error { return nil }); err == nil {
			t.Fatal("rollback recovery succeeded despite diverged file content")
		}
		if got := fix.readDisk(t, "alpha.txt"); got != external {
			t.Fatalf("rollback recovery overwrote diverged file: got %q, want %q", got, external)
		}
	})

	t.Run("rollback_receipt_with_external_edit", func(t *testing.T) {
		fix := newRecoveryFixture(t)
		persisted := marshalOp(t, fix.op)
		testutil.FailErr(t, "initial apply", fix.service.Apply(t.Context(), fix.proj, fix.op, func() error {
			persisted = marshalOp(t, fix.op)
			return nil
		}))

		saves := 0
		err := fix.service.Rollback(t.Context(), fix.op, func() error {
			saves++
			if saves == 2 {
				// Stop right after file 1 rolled back, before Applied=1 is saved.
				return errStop
			}
			persisted = marshalOp(t, fix.op)
			return nil
		})
		if !errors.Is(err, errStop) {
			t.Fatalf("Rollback err = %v, want %v", err, errStop)
		}

		external := "user-modified-during-rollback\n"
		testutil.FailErr(t, "write external bytes", os.WriteFile(filepath.Join(fix.rootDir, "beta.txt"), []byte(external), 0o644))

		restarted := fix.restart(t)
		recovered := unmarshalOp(t, persisted)
		if err := restarted.Rollback(t.Context(), recovered, func() error { return nil }); err == nil {
			t.Fatal("rollback recovery succeeded despite diverged file content")
		}
		if got := fix.readDisk(t, "beta.txt"); got != external {
			t.Fatalf("rollback recovery overwrote diverged file: got %q, want %q", got, external)
		}
	})
}

// TestNewCallerWithKnownOperationIDStillRefused verifies that receipt-based
// recovery never weakens duplicate operation ID refusal for fresh callers.
func TestNewCallerWithKnownOperationIDStillRefused(t *testing.T) {
	fix := newRecoveryFixture(t)
	initial := marshalOp(t, fix.op)
	testutil.FailErr(t, "first apply", fix.service.Apply(t.Context(), fix.proj, fix.op, func() error { return nil }))

	// Restore disk to expected bytes so validation passes, then replay a fresh
	// PhasePrepared operation with the same AttemptID (same operation IDs).
	testutil.FailErr(t, "restore alpha", os.WriteFile(filepath.Join(fix.rootDir, "alpha.txt"), []byte("alpha-after-agent\n"), 0o644))
	testutil.FailErr(t, "restore beta", os.WriteFile(filepath.Join(fix.rootDir, "beta.txt"), []byte("beta-after-agent\n"), 0o644))

	freshReplay := unmarshalOp(t, initial)
	err := fix.service.Apply(t.Context(), fix.proj, freshReplay, func() error { return nil })
	if !errors.Is(err, projectsource.ErrSourceMutationConflict) {
		t.Fatalf("fresh replay err = %v, want %v", err, projectsource.ErrSourceMutationConflict)
	}

	// Direct PrepareEffect with a known operation ID is also still refused.
	opID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(fmt.Sprintf("%s/%s/%d", fix.op.AttemptID, sourceledger.CauseSessionRewind, 0))).String()
	_, err = fix.mutations.PrepareEffect(t.Context(), sourceeffect.Plan{
		Record: sourceledger.RecordInput{
			RecordLocation: sourceledger.RecordLocation{RootID: fix.proj.Roots[0].ID, Path: "alpha.txt", EntryKind: sourceledger.EntryKindFile},
			ProjectID:      fix.proj.ID,
			BranchID:       sourcebranch.Trunk,
			FileID:         fix.op.Files[0].FileID,
			Op:             api.SourceChangeOpWrite,
			Origin:         api.SourceChangeOriginUser,
			OperationID:    opID,
			BatchID:        fix.op.AttemptID,
			Cause:          sourceledger.CauseSessionRewind,
			Before:         fix.op.Files[0].Expected.Content,
			After:          fix.op.Files[0].Target.Content,
			BeforeSHA256:   fix.op.Files[0].Expected.SHA256,
			AfterSHA256:    fix.op.Files[0].Target.SHA256,
		},
		Change: sourcefeed.Change{
			ProjectID:     fix.proj.ID,
			WorkspaceID:   fix.proj.WorkspaceID(),
			WorkspaceKind: api.SourceWorkspaceKindProject,
			RootID:        fix.proj.Roots[0].ID,
			Path:          "alpha.txt",
			Op:            api.SourceChangeOpWrite,
			Origin:        api.SourceChangeOriginUser,
			AfterSHA256:   fix.op.Files[0].Target.SHA256,
			AbsPath:       filepath.Join(fix.rootDir, "alpha.txt"),
		},
		Target: fseffect.Location{Root: fix.rootDir, Rel: "alpha.txt"},
	})
	if !errors.Is(err, projectsource.ErrSourceMutationConflict) {
		t.Fatalf("direct PrepareEffect err = %v, want %v", err, projectsource.ErrSourceMutationConflict)
	}
}

// TestSecondWriteFailureRollsBackFirstFile verifies that a failed second write
// while running does not prevent Rollback from restoring the first file.
func TestSecondWriteFailureRollsBackFirstFile(t *testing.T) {
	rootDir := t.TempDir()
	handle := testdbfixture.Open(t, "sourcerewind-fail.db")
	projectID := "proj-" + uuid.NewString()
	rootID := "root-" + uuid.NewString()
	seedProjectRoot(t, handle, projectID, rootID, rootDir)

	ledger := sourceledger.New(handle, filepath.Join(t.TempDir(), "source-content"), sourceledger.Timing{})
	mutations := projectsource.NewSourceMutationService(handle, ledger)
	proj := &project.Project{
		ID:           projectID,
		SourceBranch: sourcebranch.Trunk,
		Roots: []project.Root{
			{ID: rootID, ProjectID: projectID, Path: rootDir, IsPrimary: true},
		},
	}

	subDir := filepath.Join(rootDir, "locked")
	testutil.FailErr(t, "mkdir locked", os.MkdirAll(subDir, 0o755))
	t.Cleanup(func() { _ = os.Chmod(subDir, 0o755) })

	alphaBefore := []byte("alpha-after-agent\n")
	alphaAfter := []byte("alpha-before-agent\n")
	betaBefore := []byte("beta-after-agent\n")
	betaAfter := []byte("beta-before-agent\n")

	alphaID := seedFileHistory(t, handle, ledger, projectID, rootID, rootDir, "alpha.txt", alphaBefore)
	betaID := seedFileHistory(t, handle, ledger, projectID, rootID, rootDir, "locked/beta.txt", betaBefore)

	op := &sourcerewind.Operation{
		AttemptID:   uuid.NewString(),
		ProjectID:   projectID,
		WorkspaceID: proj.WorkspaceID(),
		Phase:       sourcerewind.PhasePrepared,
		Files: []sourcerewind.File{
			{
				RewindFile: sourceledger.RewindFile{
					FileID:   alphaID,
					BranchID: sourcebranch.Trunk,
					Expected: sourceledger.RestorableVersion{RootID: rootID, Path: "alpha.txt", State: api.SourceVersionStateContent, SHA256: textfile.SHA256(alphaBefore), Content: alphaBefore},
					Target:   sourceledger.RestorableVersion{RootID: rootID, Path: "alpha.txt", State: api.SourceVersionStateContent, SHA256: textfile.SHA256(alphaAfter), Content: alphaAfter},
				},
				RootPath:     rootDir,
				AllowedRoots: []string{rootDir},
				Mode:         0o644,
			},
			{
				RewindFile: sourceledger.RewindFile{
					FileID:   betaID,
					BranchID: sourcebranch.Trunk,
					Expected: sourceledger.RestorableVersion{RootID: rootID, Path: "locked/beta.txt", State: api.SourceVersionStateContent, SHA256: textfile.SHA256(betaBefore), Content: betaBefore},
					Target:   sourceledger.RestorableVersion{RootID: rootID, Path: "locked/beta.txt", State: api.SourceVersionStateContent, SHA256: textfile.SHA256(betaAfter), Content: betaAfter},
				},
				RootPath:     rootDir,
				AllowedRoots: []string{rootDir},
				Mode:         0o644,
			},
		},
	}

	// Lock the second file's directory so its replacement fails while running.
	testutil.FailErr(t, "lock subdir", os.Chmod(subDir, 0o555))
	svc := &sourcerewind.Service{Planner: ledger.Comparisons, Mutations: mutations}
	if err := svc.Apply(t.Context(), proj, op, func() error { return nil }); err == nil {
		t.Fatal("Apply succeeded despite read-only target directory")
	}
	testutil.FailErr(t, "unlock subdir", os.Chmod(subDir, 0o755))

	if op.Phase != sourcerewind.PhaseRolledBack || op.Applied != 0 || op.Pending {
		t.Fatalf("after failed second write: phase=%s applied=%d pending=%v", op.Phase, op.Applied, op.Pending)
	}
	gotAlpha, err := os.ReadFile(filepath.Join(rootDir, "alpha.txt"))
	testutil.FailErr(t, "read alpha", err)
	if string(gotAlpha) != string(alphaBefore) {
		t.Fatalf("alpha.txt = %q, want restored %q", gotAlpha, alphaBefore)
	}
	gotBeta, err := os.ReadFile(filepath.Join(subDir, "beta.txt"))
	testutil.FailErr(t, "read beta", err)
	if string(gotBeta) != string(betaBefore) {
		t.Fatalf("locked/beta.txt = %q, want unchanged %q", gotBeta, betaBefore)
	}

	count := func(path, cause string) int {
		var n int
		testutil.FailErr(t, "count history", handle.QueryRowContext(
			t.Context(),
			`SELECT COUNT(*) FROM source_effects e JOIN source_operations o ON o.id = e.operation_id
			 WHERE o.project_id = ? AND e.path = ? AND o.cause = ?`,
			projectID, path, cause,
		).Scan(&n))
		return n
	}
	if got := count("alpha.txt", sourceledger.CauseSessionRewind); got != 1 {
		t.Fatalf("alpha forward history = %d, want 1", got)
	}
	if got := count("alpha.txt", sourceledger.CauseSessionRewindRollback); got != 1 {
		t.Fatalf("alpha rollback history = %d, want 1", got)
	}
	if got := count("locked/beta.txt", sourceledger.CauseSessionRewind); got != 0 {
		t.Fatalf("beta forward history = %d, want 0", got)
	}
	if got := count("locked/beta.txt", sourceledger.CauseSessionRewindRollback); got != 0 {
		t.Fatalf("beta rollback history = %d, want 0", got)
	}
}

type twoFileKindSpec struct {
	name       string
	secondFile func(rootID, rootDir, fileID string) sourcerewind.File
	seedSecond func(t *testing.T, handle db.Handle, rootDir string, ledger *sourceledger.Store, projectID, rootID string) string
	assertPre  func(t *testing.T, rootDir string)
	assertPost func(t *testing.T, rootDir string)
	fwdPath    string
	revPath    string
}

func secondFileKindSpecs() []twoFileKindSpec {
	betaBefore := []byte("beta-before-rewind\n")
	betaAfter := []byte("beta-after-rewind\n")
	renameBody := []byte("renamed-file-content\n")
	removeBody := []byte("created-by-agent\n")

	return []twoFileKindSpec{
		{
			name:    "write",
			fwdPath: "beta.txt",
			revPath: "beta.txt",
			secondFile: func(rootID, rootDir, fileID string) sourcerewind.File {
				return sourcerewind.File{
					RewindFile: sourceledger.RewindFile{
						FileID:   fileID,
						BranchID: sourcebranch.Trunk,
						Expected: sourceledger.RestorableVersion{RootID: rootID, Path: "beta.txt", State: api.SourceVersionStateContent, SHA256: textfile.SHA256(betaBefore), Content: betaBefore},
						Target:   sourceledger.RestorableVersion{RootID: rootID, Path: "beta.txt", State: api.SourceVersionStateContent, SHA256: textfile.SHA256(betaAfter), Content: betaAfter},
					},
					RootPath:     rootDir,
					AllowedRoots: []string{rootDir},
					Mode:         0o644,
				}
			},
			seedSecond: func(t *testing.T, handle db.Handle, rootDir string, ledger *sourceledger.Store, projectID, rootID string) string {
				return seedFileHistory(t, handle, ledger, projectID, rootID, rootDir, "beta.txt", betaBefore)
			},
			assertPre: func(t *testing.T, rootDir string) {
				raw, err := os.ReadFile(filepath.Join(rootDir, "beta.txt"))
				testutil.FailErr(t, "read pre beta", err)
				if string(raw) != string(betaBefore) {
					t.Fatalf("beta.txt = %q, want %q", raw, betaBefore)
				}
			},
			assertPost: func(t *testing.T, rootDir string) {
				raw, err := os.ReadFile(filepath.Join(rootDir, "beta.txt"))
				testutil.FailErr(t, "read post beta", err)
				if string(raw) != string(betaAfter) {
					t.Fatalf("beta.txt = %q, want %q", raw, betaAfter)
				}
			},
		},
		{
			name:    "rename",
			fwdPath: "beta-old.txt",
			revPath: "beta-new.txt",
			secondFile: func(rootID, rootDir, fileID string) sourcerewind.File {
				return sourcerewind.File{
					RewindFile: sourceledger.RewindFile{
						FileID:   fileID,
						BranchID: sourcebranch.Trunk,
						Expected: sourceledger.RestorableVersion{RootID: rootID, Path: "beta-new.txt", State: api.SourceVersionStateContent, SHA256: textfile.SHA256(renameBody), Content: renameBody},
						Target:   sourceledger.RestorableVersion{RootID: rootID, Path: "beta-old.txt", State: api.SourceVersionStateContent, SHA256: textfile.SHA256(renameBody), Content: renameBody},
					},
					RootPath:     rootDir,
					AllowedRoots: []string{rootDir},
					Mode:         0o644,
				}
			},
			seedSecond: func(t *testing.T, handle db.Handle, rootDir string, ledger *sourceledger.Store, projectID, rootID string) string {
				return seedFileHistory(t, handle, ledger, projectID, rootID, rootDir, "beta-new.txt", renameBody)
			},
			assertPre: func(t *testing.T, rootDir string) {
				raw, err := os.ReadFile(filepath.Join(rootDir, "beta-new.txt"))
				testutil.FailErr(t, "read pre rename src", err)
				if string(raw) != string(renameBody) {
					t.Fatalf("beta-new.txt = %q, want %q", raw, renameBody)
				}
				if _, err := os.Lstat(filepath.Join(rootDir, "beta-old.txt")); !os.IsNotExist(err) {
					t.Fatalf("beta-old.txt should be absent, err=%v", err)
				}
			},
			assertPost: func(t *testing.T, rootDir string) {
				raw, err := os.ReadFile(filepath.Join(rootDir, "beta-old.txt"))
				testutil.FailErr(t, "read post rename dst", err)
				if string(raw) != string(renameBody) {
					t.Fatalf("beta-old.txt = %q, want %q", raw, renameBody)
				}
				if _, err := os.Lstat(filepath.Join(rootDir, "beta-new.txt")); !os.IsNotExist(err) {
					t.Fatalf("beta-new.txt should be absent, err=%v", err)
				}
			},
		},
		{
			name:    "removal",
			fwdPath: "beta.txt",
			revPath: "beta.txt",
			secondFile: func(rootID, rootDir, fileID string) sourcerewind.File {
				return sourcerewind.File{
					RewindFile: sourceledger.RewindFile{
						FileID:   fileID,
						BranchID: sourcebranch.Trunk,
						Expected: sourceledger.RestorableVersion{RootID: rootID, Path: "beta.txt", State: api.SourceVersionStateContent, SHA256: textfile.SHA256(removeBody), Content: removeBody},
						Target:   sourceledger.RestorableVersion{RootID: rootID, Path: "beta.txt", State: api.SourceVersionStateAbsent},
					},
					RootPath:     rootDir,
					AllowedRoots: []string{rootDir},
					Mode:         0o644,
				}
			},
			seedSecond: func(t *testing.T, handle db.Handle, rootDir string, ledger *sourceledger.Store, projectID, rootID string) string {
				return seedFileHistory(t, handle, ledger, projectID, rootID, rootDir, "beta.txt", removeBody)
			},
			assertPre: func(t *testing.T, rootDir string) {
				raw, err := os.ReadFile(filepath.Join(rootDir, "beta.txt"))
				testutil.FailErr(t, "read pre removal", err)
				if string(raw) != string(removeBody) {
					t.Fatalf("beta.txt = %q, want %q", raw, removeBody)
				}
			},
			assertPost: func(t *testing.T, rootDir string) {
				if _, err := os.Lstat(filepath.Join(rootDir, "beta.txt")); !os.IsNotExist(err) {
					t.Fatalf("beta.txt should be absent after removal, err=%v", err)
				}
			},
		},
	}
}

func prepareStepRow(t *testing.T, mutations *projectsource.SourceMutationService, proj *project.Project, op *sourcerewind.Operation, index int, reverse bool) {
	t.Helper()
	f := op.Files[index]
	before, after := f.Expected, f.Target
	cause := sourceledger.CauseSessionRewind
	if reverse {
		before, after = after, before
		cause = sourceledger.CauseSessionRewindRollback
	}
	changeOp := api.SourceChangeOpWrite
	if before.State == api.SourceVersionStateAbsent {
		changeOp = api.SourceChangeOpCreate
	}
	if after.State == api.SourceVersionStateAbsent {
		changeOp = api.SourceChangeOpDelete
	}
	if before.Path != after.Path {
		changeOp = api.SourceChangeOpRename
	}
	opID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(fmt.Sprintf("%s/%s/%d", op.AttemptID, cause, index))).String()
	plan := sourceeffect.Plan{
		Record: sourceledger.RecordInput{
			RecordLocation: sourceledger.RecordLocation{RootID: after.RootID, Path: after.Path, EntryKind: sourceledger.EntryKindFile},
			ProjectID:      op.ProjectID, BranchID: f.BranchID, FileID: f.FileID, DerivedFromVersionID: after.ID,
			Op: changeOp, Origin: api.SourceChangeOriginUser, PersonID: op.PersonID, OperationID: opID,
			BatchID: op.AttemptID, Cause: cause, Before: before.Content, After: after.Content,
			BeforeSHA256: before.SHA256, AfterSHA256: after.SHA256,
		},
		Change: sourcefeed.Change{
			ProjectID: op.ProjectID, WorkspaceID: op.WorkspaceID, WorkspaceKind: api.SourceWorkspaceKindProject,
			RootID: after.RootID, Path: after.Path, Op: changeOp, Origin: api.SourceChangeOriginUser,
			AfterSHA256: after.SHA256, AbsPath: filepath.Join(f.RootPath, filepath.FromSlash(after.Path)),
		},
		Target: fseffect.Location{Root: f.RootPath, Rel: filepath.FromSlash(after.Path)},
	}
	if changeOp == api.SourceChangeOpRename {
		plan.Record.FromRootID = before.RootID
		plan.Record.FromPath = before.Path
		plan.Change.FromPath = before.Path
		plan.Change.FromAbsPath = filepath.Join(f.RootPath, filepath.FromSlash(before.Path))
		plan.From = fseffect.Location{Root: f.RootPath, Rel: filepath.FromSlash(before.Path)}
	}
	// Persist the prepared row and stop before touching disk.
	_, err := mutations.PrepareEffect(t.Context(), plan)
	testutil.FailErr(t, "prepare interrupted step row", err)
}

func setupTwoFileRecoveryFixture(t *testing.T, spec twoFileKindSpec, alphaBefore, alphaAfter []byte) (*recoveryFixture, string) {
	t.Helper()
	rootDir := t.TempDir()
	handle := testdbfixture.Open(t, "sourcerewind-"+spec.name+".db")
	projectID := "proj-" + uuid.NewString()
	rootID := "root-" + uuid.NewString()
	seedProjectRoot(t, handle, projectID, rootID, rootDir)

	ledger := sourceledger.New(handle, filepath.Join(t.TempDir(), "source-content"), sourceledger.Timing{})
	mutations := projectsource.NewSourceMutationService(handle, ledger)
	proj := &project.Project{
		ID:           projectID,
		SourceBranch: sourcebranch.Trunk,
		Roots:        []project.Root{{ID: rootID, ProjectID: projectID, Path: rootDir, IsPrimary: true}},
	}

	alphaID := seedFileHistory(t, handle, ledger, projectID, rootID, rootDir, "alpha.txt", alphaBefore)
	betaID := spec.seedSecond(t, handle, rootDir, ledger, projectID, rootID)

	op := &sourcerewind.Operation{
		AttemptID:   uuid.NewString(),
		ProjectID:   projectID,
		WorkspaceID: proj.WorkspaceID(),
		Phase:       sourcerewind.PhasePrepared,
		Files: []sourcerewind.File{
			{
				RewindFile: sourceledger.RewindFile{
					FileID:   alphaID,
					BranchID: sourcebranch.Trunk,
					Expected: sourceledger.RestorableVersion{RootID: rootID, Path: "alpha.txt", State: api.SourceVersionStateContent, SHA256: textfile.SHA256(alphaBefore), Content: alphaBefore},
					Target:   sourceledger.RestorableVersion{RootID: rootID, Path: "alpha.txt", State: api.SourceVersionStateContent, SHA256: textfile.SHA256(alphaAfter), Content: alphaAfter},
				},
				RootPath:     rootDir,
				AllowedRoots: []string{rootDir},
				Mode:         0o644,
			},
			spec.secondFile(rootID, rootDir, betaID),
		},
	}

	return &recoveryFixture{
		handle:    handle,
		ledger:    ledger,
		mutations: mutations,
		service:   &sourcerewind.Service{Planner: ledger.Comparisons, Mutations: mutations},
		proj:      proj,
		rootDir:   rootDir,
		op:        op,
	}, rootDir
}

// TestStopAfterPrepareBeforeDiskMutationAcrossOpKinds verifies recovery when
// the app stops after saving the mutation row and before changing disk, for
// write, rename, and removal in both forward and rollback directions.
func TestStopAfterPrepareBeforeDiskMutationAcrossOpKinds(t *testing.T) {
	alphaBefore := []byte("alpha-after-agent\n")
	alphaAfter := []byte("alpha-before-agent\n")
	errStop := errors.New("stop after file 0")

	for _, spec := range secondFileKindSpecs() {
		t.Run(spec.name+"_forward_stop_before_write_recover_forward", func(t *testing.T) {
			fix, rootDir := setupTwoFileRecoveryFixture(t, spec, alphaBefore, alphaAfter)
			persisted := marshalOp(t, fix.op)
			saves := 0
			err := fix.service.Apply(t.Context(), fix.proj, fix.op, func() error {
				saves++
				if saves <= 4 {
					persisted = marshalOp(t, fix.op)
				}
				if saves >= 4 {
					// Stop after file 0 is applied and file 1 Pending=true is saved.
					return errStop
				}
				return nil
			})
			if !errors.Is(err, errStop) {
				t.Fatalf("Apply err = %v, want %v", err, errStop)
			}

			// Simulate process stopping right after PrepareEffect saved row 1.
			recovered := unmarshalOp(t, persisted)
			prepareStepRow(t, fix.mutations, fix.proj, recovered, 1, false)
			restarted := fix.restart(t)

			testutil.FailErr(t, "forward recovery", restarted.Apply(t.Context(), fix.proj, recovered, func() error {
				persisted = marshalOp(t, recovered)
				return nil
			}))
			if recovered.Phase != sourcerewind.PhaseFilesApplied || recovered.Applied != 2 || recovered.Pending {
				t.Fatalf("state = phase=%s applied=%d pending=%v", recovered.Phase, recovered.Applied, recovered.Pending)
			}
			if got := fix.readDisk(t, "alpha.txt"); got != string(alphaAfter) {
				t.Fatalf("alpha.txt = %q, want %q", got, alphaAfter)
			}
			spec.assertPost(t, rootDir)
			if got := fix.countHistory(t, "alpha.txt", sourceledger.CauseSessionRewind); got != 1 {
				t.Fatalf("alpha forward history = %d, want 1", got)
			}
			if got := fix.countHistory(t, spec.fwdPath, sourceledger.CauseSessionRewind); got != 1 {
				t.Fatalf("second file forward history = %d, want 1", got)
			}
		})

		t.Run(spec.name+"_forward_stop_before_write_recover_rollback", func(t *testing.T) {
			fix, rootDir := setupTwoFileRecoveryFixture(t, spec, alphaBefore, alphaAfter)
			persisted := marshalOp(t, fix.op)
			saves := 0
			err := fix.service.Apply(t.Context(), fix.proj, fix.op, func() error {
				saves++
				if saves <= 4 {
					persisted = marshalOp(t, fix.op)
				}
				if saves >= 4 {
					return errStop
				}
				return nil
			})
			if !errors.Is(err, errStop) {
				t.Fatalf("Apply err = %v, want %v", err, errStop)
			}

			recovered := unmarshalOp(t, persisted)
			prepareStepRow(t, fix.mutations, fix.proj, recovered, 1, false)
			restarted := fix.restart(t)

			testutil.FailErr(t, "rollback recovery", restarted.Rollback(t.Context(), recovered, func() error {
				persisted = marshalOp(t, recovered)
				return nil
			}))
			if recovered.Phase != sourcerewind.PhaseRolledBack || recovered.Applied != 0 || recovered.Pending {
				t.Fatalf("state = phase=%s applied=%d pending=%v", recovered.Phase, recovered.Applied, recovered.Pending)
			}
			if got := fix.readDisk(t, "alpha.txt"); got != string(alphaBefore) {
				t.Fatalf("alpha.txt = %q, want %q", got, alphaBefore)
			}
			spec.assertPre(t, rootDir)
			if got := fix.countHistory(t, "alpha.txt", sourceledger.CauseSessionRewind); got != 1 {
				t.Fatalf("alpha forward history = %d, want 1", got)
			}
			if got := fix.countHistory(t, "alpha.txt", sourceledger.CauseSessionRewindRollback); got != 1 {
				t.Fatalf("alpha rollback history = %d, want 1", got)
			}
			if got := fix.countHistory(t, spec.fwdPath, sourceledger.CauseSessionRewind); got != 0 {
				t.Fatalf("second file forward history = %d, want 0", got)
			}
			if got := fix.countHistory(t, spec.revPath, sourceledger.CauseSessionRewindRollback); got != 0 {
				t.Fatalf("second file rollback history = %d, want 0", got)
			}
		})

		t.Run(spec.name+"_rollback_stop_before_write_recover_rollback", func(t *testing.T) {
			fix, rootDir := setupTwoFileRecoveryFixture(t, spec, alphaBefore, alphaAfter)
			persisted := marshalOp(t, fix.op)
			testutil.FailErr(t, "initial apply", fix.service.Apply(t.Context(), fix.proj, fix.op, func() error {
				persisted = marshalOp(t, fix.op)
				return nil
			}))

			// Enter PhaseRollingBack and stop before rolling back file 1.
			saves := 0
			err := fix.service.Rollback(t.Context(), fix.op, func() error {
				saves++
				if saves == 1 {
					persisted = marshalOp(t, fix.op)
					return errStop
				}
				return errStop
			})
			if !errors.Is(err, errStop) {
				t.Fatalf("Rollback err = %v, want %v", err, errStop)
			}

			// Simulate process stopping right after PrepareEffect saved rollback row 1.
			recovered := unmarshalOp(t, persisted)
			prepareStepRow(t, fix.mutations, fix.proj, recovered, 1, true)
			restarted := fix.restart(t)

			testutil.FailErr(t, "resume rollback", restarted.Rollback(t.Context(), recovered, func() error {
				persisted = marshalOp(t, recovered)
				return nil
			}))
			if recovered.Phase != sourcerewind.PhaseRolledBack || recovered.Applied != 0 || recovered.Pending {
				t.Fatalf("state = phase=%s applied=%d pending=%v", recovered.Phase, recovered.Applied, recovered.Pending)
			}
			if got := fix.readDisk(t, "alpha.txt"); got != string(alphaBefore) {
				t.Fatalf("alpha.txt = %q, want %q", got, alphaBefore)
			}
			spec.assertPre(t, rootDir)
			if got := fix.countHistory(t, "alpha.txt", sourceledger.CauseSessionRewind); got != 1 {
				t.Fatalf("alpha forward history = %d, want 1", got)
			}
			if got := fix.countHistory(t, "alpha.txt", sourceledger.CauseSessionRewindRollback); got != 1 {
				t.Fatalf("alpha rollback history = %d, want 1", got)
			}
			if got := fix.countHistory(t, spec.fwdPath, sourceledger.CauseSessionRewind); got != 1 {
				t.Fatalf("second file forward history = %d, want 1", got)
			}
			if got := fix.countHistory(t, spec.revPath, sourceledger.CauseSessionRewindRollback); got != 1 {
				t.Fatalf("second file rollback history = %d, want 1", got)
			}
		})
	}
}

type prepareHookJournal struct {
	sourceeffect.Journal
	onPrepare func(sourceeffect.Plan)
}

func (j *prepareHookJournal) PrepareEffect(ctx context.Context, plan sourceeffect.Plan) (sourceeffect.Pending, error) {
	p, err := j.Journal.PrepareEffect(ctx, plan)
	if err == nil && j.onPrepare != nil {
		j.onPrepare(plan)
	}
	return p, err
}

func TestExternalWriteMatchingTargetIsNotCompensatedAsRewind(t *testing.T) {
	t.Run("single_file_external_write_matching_target_is_not_attributed", func(t *testing.T) {
		fix := newRecoveryFixture(t)
		fix.op.Files = fix.op.Files[:1]
		targetBytes := string(fix.op.Files[0].Target.Content)
		injected := false
		fix.service.Mutations = &prepareHookJournal{
			Journal: fix.mutations,
			onPrepare: func(plan sourceeffect.Plan) {
				if !injected && plan.Record.Path == "alpha.txt" {
					injected = true
					testutil.FailErr(t, "external write matching target",
						os.WriteFile(filepath.Join(fix.rootDir, "alpha.txt"), []byte(targetBytes), 0o644))
				}
			},
		}
		err := fix.service.Apply(t.Context(), fix.proj, fix.op, func() error { return nil })
		if err == nil {
			t.Fatal("Apply succeeded despite external write replacing alpha.txt before publication")
		}
		if got := fix.readDisk(t, "alpha.txt"); got != targetBytes {
			t.Fatalf("alpha.txt = %q, want external write %q retained", got, targetBytes)
		}
		if got := fix.countHistory(t, "alpha.txt", sourceledger.CauseSessionRewind); got != 0 {
			t.Fatalf("alpha rewind history = %d, want 0", got)
		}
		if got := fix.countHistory(t, "alpha.txt", sourceledger.CauseSessionRewindRollback); got != 0 {
			t.Fatalf("alpha rollback history = %d, want 0", got)
		}
	})

	t.Run("two_file_rollback_does_not_reverse_external_write_matching_target", func(t *testing.T) {
		fix := newRecoveryFixture(t)
		targetBytes := string(fix.op.Files[0].Target.Content)
		injected := false
		fix.service.Mutations = &prepareHookJournal{
			Journal: fix.mutations,
			onPrepare: func(plan sourceeffect.Plan) {
				if !injected && plan.Record.Path == "alpha.txt" {
					injected = true
					testutil.FailErr(t, "external write matching target",
						os.WriteFile(filepath.Join(fix.rootDir, "alpha.txt"), []byte(targetBytes), 0o644))
					testutil.FailErr(t, "external diverge on beta",
						os.WriteFile(filepath.Join(fix.rootDir, "beta.txt"), []byte("beta-external-diverge\n"), 0o644))
				}
			},
		}
		err := fix.service.Apply(t.Context(), fix.proj, fix.op, func() error { return nil })
		if err == nil {
			t.Fatal("Apply succeeded despite external writes")
		}
		if got := fix.readDisk(t, "alpha.txt"); got != targetBytes {
			t.Fatalf("alpha.txt = %q, want external write %q retained (not compensated back to A)", got, targetBytes)
		}
		if got := fix.readDisk(t, "beta.txt"); got != "beta-external-diverge\n" {
			t.Fatalf("beta.txt = %q, want external write retained", got)
		}
		if got := fix.countHistory(t, "alpha.txt", sourceledger.CauseSessionRewind); got != 0 {
			t.Fatalf("alpha rewind history = %d, want 0", got)
		}
		if got := fix.countHistory(t, "alpha.txt", sourceledger.CauseSessionRewindRollback); got != 0 {
			t.Fatalf("alpha rollback history = %d, want 0", got)
		}
	})

	t.Run("rename_external_write_matching_target_is_not_adopted", func(t *testing.T) {
		fix := newRecoveryFixture(t)
		fix.op.Files = fix.op.Files[:1]
		fix.op.Files[0].Target.Path = "renamed.txt"
		fix.op.Files[0].Target.Content = fix.op.Files[0].Expected.Content
		fix.op.Files[0].Target.SHA256 = fix.op.Files[0].Expected.SHA256
		targetBytes := string(fix.op.Files[0].Target.Content)
		injected := false
		fix.service.Mutations = &prepareHookJournal{
			Journal: fix.mutations,
			onPrepare: func(plan sourceeffect.Plan) {
				if !injected && plan.Record.Path == "renamed.txt" {
					injected = true
					testutil.FailErr(t, "external write at rename target",
						os.WriteFile(filepath.Join(fix.rootDir, "renamed.txt"), []byte(targetBytes), 0o644))
				}
			},
		}
		err := fix.service.Apply(t.Context(), fix.proj, fix.op, func() error { return nil })
		if err == nil {
			t.Fatal("Apply succeeded despite external file already present at rename target")
		}
		if got := fix.readDisk(t, "renamed.txt"); got != targetBytes {
			t.Fatalf("renamed.txt = %q, want external file %q retained", got, targetBytes)
		}
		if got := fix.readDisk(t, "alpha.txt"); got != targetBytes {
			t.Fatalf("alpha.txt = %q, want original file %q retained", got, targetBytes)
		}
		if got := fix.countHistory(t, "renamed.txt", sourceledger.CauseSessionRewind); got != 0 {
			t.Fatalf("renamed rewind history = %d, want 0", got)
		}
		if got := fix.countHistory(t, "renamed.txt", sourceledger.CauseSessionRewindRollback); got != 0 {
			t.Fatalf("renamed rollback history = %d, want 0", got)
		}
	})

	t.Run("create_uses_noreplace_when_external_file_appears_at_absent_target", func(t *testing.T) {
		fix := newRecoveryFixture(t)
		fix.op.Files = fix.op.Files[:1]
		testutil.FailErr(t, "remove alpha so expected is absent", os.Remove(filepath.Join(fix.rootDir, "alpha.txt")))
		fix.op.Files[0].Expected = sourceledger.RestorableVersion{
			RootID: fix.op.Files[0].Target.RootID,
			Path:   "alpha.txt",
			State:  api.SourceVersionStateAbsent,
		}
		externalBytes := "external-created-file\n"
		injected := false
		fix.service.Mutations = &prepareHookJournal{
			Journal: fix.mutations,
			onPrepare: func(plan sourceeffect.Plan) {
				if !injected && plan.Record.Path == "alpha.txt" {
					injected = true
					testutil.FailErr(t, "external create at absent target",
						os.WriteFile(filepath.Join(fix.rootDir, "alpha.txt"), []byte(externalBytes), 0o644))
				}
			},
		}
		err := fix.service.Apply(t.Context(), fix.proj, fix.op, func() error { return nil })
		if err == nil {
			t.Fatal("Apply succeeded despite external file created at absent target")
		}
		if got := fix.readDisk(t, "alpha.txt"); got != externalBytes {
			t.Fatalf("alpha.txt = %q, want external file %q preserved", got, externalBytes)
		}
		if got := fix.countHistory(t, "alpha.txt", sourceledger.CauseSessionRewind); got != 0 {
			t.Fatalf("alpha rewind history = %d, want 0", got)
		}
	})

	t.Run("external_delete_before_rewind_delete_is_not_claimed_or_restored", func(t *testing.T) {
		fix := newRecoveryFixture(t)
		fix.op.Files = fix.op.Files[:1]
		fix.op.Files[0].Target = sourceledger.RestorableVersion{
			RootID: fix.op.Files[0].Expected.RootID,
			Path:   "alpha.txt",
			State:  api.SourceVersionStateAbsent,
		}
		injected := false
		fix.service.Mutations = &prepareHookJournal{
			Journal: fix.mutations,
			onPrepare: func(plan sourceeffect.Plan) {
				if !injected && plan.Record.Path == "alpha.txt" {
					injected = true
					testutil.FailErr(t, "external delete before rewind delete",
						os.Remove(filepath.Join(fix.rootDir, "alpha.txt")))
				}
			},
		}
		err := fix.service.Apply(t.Context(), fix.proj, fix.op, func() error { return nil })
		if err == nil {
			t.Fatal("Apply succeeded despite external deletion before rewind delete")
		}
		if _, statErr := os.Lstat(filepath.Join(fix.rootDir, "alpha.txt")); !os.IsNotExist(statErr) {
			t.Fatalf("alpha.txt was recreated by rollback after external deletion: %v", statErr)
		}
		if got := fix.countHistory(t, "alpha.txt", sourceledger.CauseSessionRewind); got != 0 {
			t.Fatalf("alpha rewind history = %d, want 0", got)
		}
		if got := fix.countHistory(t, "alpha.txt", sourceledger.CauseSessionRewindRollback); got != 0 {
			t.Fatalf("alpha rollback history = %d, want 0", got)
		}
	})
}

func TestInterruptedRenameBetweenWriteAndRemoveFinishesOnRecovery(t *testing.T) {
	fix := newRecoveryFixture(t)
	fix.op.Files = fix.op.Files[:1]
	fix.op.Files[0].Target.Path = "renamed.txt"
	fix.op.Files[0].Target.Content = fix.op.Files[0].Expected.Content
	fix.op.Files[0].Target.SHA256 = fix.op.Files[0].Expected.SHA256
	content := fix.op.Files[0].Expected.Content

	// Simulate a stop right after PrepareEffect and publishing renamed.txt,
	// before removing alpha.txt.
	fix.op.Phase = sourcerewind.PhaseApplying
	fix.op.Pending = true
	fix.op.Applied = 0
	effect, err := sourcerewind.BuildFileEffectForTest(fix.op, 0, false, 0)
	testutil.FailErr(t, "build interrupted rename effect", err)
	_, err = fix.mutations.PrepareEffect(t.Context(), effect)
	testutil.FailErr(t, "prepare interrupted rename", err)
	testutil.FailErr(t, "publish target before simulated crash",
		os.WriteFile(filepath.Join(fix.rootDir, "renamed.txt"), content, 0o644))

	// Restart recovery must finish by removing alpha.txt and committing the rename.
	restarted := fix.restart(t)
	testutil.FailErr(t, "recover interrupted rename", restarted.Apply(t.Context(), fix.proj, fix.op, func() error { return nil }))
	if got := fix.readDisk(t, "renamed.txt"); got != string(content) {
		t.Fatalf("renamed.txt = %q, want %q", got, content)
	}
	if _, statErr := os.Lstat(filepath.Join(fix.rootDir, "alpha.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("source alpha.txt still exists after rename recovery: %v", statErr)
	}
	if got := fix.countHistory(t, "renamed.txt", sourceledger.CauseSessionRewind); got != 1 {
		t.Fatalf("renamed rewind history = %d, want 1", got)
	}
}

func TestRenamedFileStopBeforeReceiptRecoversCommitted(t *testing.T) {
	fix := newRecoveryFixture(t)
	fix.op.Files = fix.op.Files[:1]
	fix.op.Files[0].Target.Path = "renamed.txt"
	fix.op.Files[0].Target.Content = fix.op.Files[0].Expected.Content
	fix.op.Files[0].Target.SHA256 = fix.op.Files[0].Expected.SHA256
	content := fix.op.Files[0].Expected.Content

	// Prepare rename, complete the rename on disk, then stop before Finish.
	fix.op.Phase = sourcerewind.PhaseApplying
	fix.op.Pending = true
	fix.op.Applied = 0
	effect, err := sourcerewind.BuildFileEffectForTest(fix.op, 0, false, 0)
	testutil.FailErr(t, "build rename effect before crash", err)
	_, err = fix.mutations.PrepareEffect(t.Context(), effect)
	testutil.FailErr(t, "prepare rename before crash", err)
	testutil.FailErr(t, "rename on disk before crash",
		os.Rename(filepath.Join(fix.rootDir, "alpha.txt"), filepath.Join(fix.rootDir, "renamed.txt")))

	// Restart recovery must confirm the pure rename (equal digests) as committed.
	restarted := fix.restart(t)
	testutil.FailErr(t, "resume apply after rename recovery", restarted.Apply(t.Context(), fix.proj, fix.op, func() error { return nil }))
	if got := fix.readDisk(t, "renamed.txt"); got != string(content) {
		t.Fatalf("renamed.txt = %q, want %q", got, content)
	}
	if _, statErr := os.Lstat(filepath.Join(fix.rootDir, "alpha.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("alpha.txt still exists after rename recovery: %v", statErr)
	}
	if got := fix.countHistory(t, "renamed.txt", sourceledger.CauseSessionRewind); got != 1 {
		t.Fatalf("renamed rewind history = %d, want 1", got)
	}
}

func TestRollbackRemovesInterruptedRenameTargetAndRestoresEarlierFiles(t *testing.T) {
	fix := newRecoveryFixture(t)
	alphaBefore := string(fix.op.Files[0].Expected.Content)
	betaContent := fix.op.Files[1].Expected.Content
	fix.op.Files[1].Target.Path = "beta-renamed.txt"
	fix.op.Files[1].Target.Content = betaContent
	fix.op.Files[1].Target.SHA256 = fix.op.Files[1].Expected.SHA256

	// Apply file 0 (alpha.txt), then simulate a crash during file 1's rename
	// right after writing beta-renamed.txt and before removing beta.txt.
	testutil.FailErr(t, "apply alpha first",
		os.WriteFile(filepath.Join(fix.rootDir, "alpha.txt"), fix.op.Files[0].Target.Content, 0o644))
	fix.op.Phase = sourcerewind.PhaseApplying
	fix.op.Applied = 1
	fix.op.Pending = true
	effect, err := sourcerewind.BuildFileEffectForTest(fix.op, 1, false, 0)
	testutil.FailErr(t, "build interrupted rename effect for rollback", err)
	_, err = fix.mutations.PrepareEffect(t.Context(), effect)
	testutil.FailErr(t, "prepare interrupted rename for rollback", err)
	testutil.FailErr(t, "publish beta-renamed.txt before crash",
		os.WriteFile(filepath.Join(fix.rootDir, "beta-renamed.txt"), betaContent, 0o644))

	restarted := fix.restart(t)
	testutil.FailErr(t, "rollback interrupted rename", restarted.Rollback(t.Context(), fix.op, func() error { return nil }))
	if _, statErr := os.Lstat(filepath.Join(fix.rootDir, "beta-renamed.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("beta-renamed.txt still exists after rollback: %v", statErr)
	}
	if got := fix.readDisk(t, "beta.txt"); got != string(betaContent) {
		t.Fatalf("beta.txt = %q, want %q", got, betaContent)
	}
	if got := fix.readDisk(t, "alpha.txt"); got != alphaBefore {
		t.Fatalf("alpha.txt = %q, want restored %q", got, alphaBefore)
	}
}

func TestUncommittedStepClearsPendingBeforeRollbackAndSurvivesRestart(t *testing.T) {
	fix := newRecoveryFixture(t)
	fix.op.Files = fix.op.Files[:1]
	fix.op.Files[0].Target.Path = "renamed.txt"
	fix.op.Files[0].Target.Content = fix.op.Files[0].Expected.Content
	fix.op.Files[0].Target.SHA256 = fix.op.Files[0].Expected.SHA256
	content := string(fix.op.Files[0].Expected.Content)

	injected := false
	fix.service.Mutations = &prepareHookJournal{
		Journal: fix.mutations,
		onPrepare: func(plan sourceeffect.Plan) {
			if !injected && plan.Record.Path == "renamed.txt" {
				injected = true
				testutil.FailErr(t, "external write at rename target",
					os.WriteFile(filepath.Join(fix.rootDir, "renamed.txt"), []byte(content), 0o644))
			}
		},
	}

	var savedPendingClearedBeforeRollback bool
	var sawRollbackPhase bool
	save := func() error {
		if fix.op.Phase == sourcerewind.PhaseRollingBack {
			sawRollbackPhase = true
		}
		if !sawRollbackPhase && injected && !fix.op.Pending {
			savedPendingClearedBeforeRollback = true
		}
		return nil
	}

	err := fix.service.Apply(t.Context(), fix.proj, fix.op, save)
	if err == nil {
		t.Fatal("Apply succeeded despite external file at rename target")
	}
	if !savedPendingClearedBeforeRollback {
		t.Fatal("Pending was not cleared and saved before Rollback ran")
	}
	if fix.op.Pending {
		t.Fatal("op.Pending remained true after uncommitted step")
	}
	if got := fix.readDisk(t, "alpha.txt"); got != content {
		t.Fatalf("alpha.txt = %q, want %q", got, content)
	}
	if got := fix.readDisk(t, "renamed.txt"); got != content {
		t.Fatalf("renamed.txt = %q, want external file %q retained", got, content)
	}

	// Simulate a restart after the cleared Pending state: external renamed.txt
	// must NOT be adopted to delete alpha.txt.
	restarted := fix.restart(t)
	if err := restarted.Rollback(t.Context(), fix.op, func() error { return nil }); err != nil {
		t.Fatalf("restart rollback after cleared Pending: %v", err)
	}
	if got := fix.readDisk(t, "alpha.txt"); got != content {
		t.Fatalf("alpha.txt after restart = %q, want %q", got, content)
	}
	if got := fix.readDisk(t, "renamed.txt"); got != content {
		t.Fatalf("renamed.txt after restart = %q, want external file %q retained", got, content)
	}
}

func TestRenameTakeBackFailureStaysPendingAndDoesNotRollBack(t *testing.T) {
	fix := newRecoveryFixture(t)
	fix.op.Files = fix.op.Files[:1]
	fix.op.Files[0].Target.Path = "renamed.txt"
	fix.op.Files[0].Target.Content = fix.op.Files[0].Expected.Content
	fix.op.Files[0].Target.SHA256 = fix.op.Files[0].Expected.SHA256

	restore := sourcerewind.SetTestHookBeforeRenameRemove(func() {
		testutil.FailErr(t, "mutate source before remove",
			os.WriteFile(filepath.Join(fix.rootDir, "alpha.txt"), []byte("external-src\n"), 0o644))
		testutil.FailErr(t, "mutate target before take-back",
			os.WriteFile(filepath.Join(fix.rootDir, "renamed.txt"), []byte("external-dst\n"), 0o644))
	})
	t.Cleanup(restore)

	err := fix.service.Apply(t.Context(), fix.proj, fix.op, func() error { return nil })
	if err == nil {
		t.Fatal("Apply succeeded despite rename take-back failure")
	}
	if !strings.Contains(err.Error(), "alpha.txt") || !strings.Contains(err.Error(), "renamed.txt") {
		t.Fatalf("Apply error = %q, want both alpha.txt and renamed.txt named", err.Error())
	}
	if !fix.op.Pending {
		t.Fatal("op.Pending was cleared after unsettled rename take-back failure")
	}
	if fix.op.Phase == sourcerewind.PhaseRolledBack {
		t.Fatalf("op.Phase = %s, must not end as rolled back", fix.op.Phase)
	}

	rbErr := fix.service.Rollback(t.Context(), fix.op, func() error { return nil })
	if rbErr == nil {
		t.Fatal("Rollback succeeded despite unsettled rename take-back failure")
	}
	if !fix.op.Pending {
		t.Fatal("op.Pending was cleared by Rollback")
	}
	if fix.op.Phase == sourcerewind.PhaseRolledBack {
		t.Fatalf("op.Phase = %s after Rollback, must not end as rolled back", fix.op.Phase)
	}
	if got := fix.readDisk(t, "renamed.txt"); got != "external-dst\n" {
		t.Fatalf("renamed.txt = %q, want diverged target preserved", got)
	}
}

func TestRemoveRestoreFailureStaysPendingAndNamesQuarantine(t *testing.T) {
	fix := newRecoveryFixture(t)
	fix.op.Files = fix.op.Files[:1]
	origContent := string(fix.op.Files[0].Expected.Content)
	fix.op.Files[0].Target.State = api.SourceVersionStateAbsent
	fix.op.Files[0].Target.Content = nil
	fix.op.Files[0].Target.SHA256 = ""

	restore := sourcerewind.SetTestHookBeforeRemoveCommit(func() error {
		// Re-occupy alpha.txt while the original file is quarantined so
		// restoreStagedEntry fails and leaves the user's file at .paintedwolf-remove-*.
		testutil.FailErr(t, "re-occupy alpha.txt during remove",
			os.WriteFile(filepath.Join(fix.rootDir, "alpha.txt"), []byte("concurrent-file\n"), 0o644))
		return errors.New("refused removal")
	})
	t.Cleanup(restore)

	err := fix.service.Apply(t.Context(), fix.proj, fix.op, func() error { return nil })
	if err == nil {
		t.Fatal("Apply succeeded despite remove restore failure")
	}
	if !strings.Contains(err.Error(), ".paintedwolf-remove-") {
		t.Fatalf("Apply error = %q, want quarantine name .paintedwolf-remove-", err.Error())
	}
	if !fix.op.Pending {
		t.Fatal("op.Pending was cleared after remove restore failure")
	}
	if fix.op.Phase == sourcerewind.PhaseRolledBack {
		t.Fatalf("op.Phase = %s, must not end as rolled back", fix.op.Phase)
	}

	entries, readErr := os.ReadDir(fix.rootDir)
	testutil.FailErr(t, "read root dir", readErr)
	var quarantineName string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".paintedwolf-remove-") {
			quarantineName = entry.Name()
			break
		}
	}
	if quarantineName == "" {
		t.Fatal("expected quarantined .paintedwolf-remove-* file on disk")
	}
	if !strings.Contains(err.Error(), quarantineName) || !strings.Contains(err.Error(), "alpha.txt") {
		t.Fatalf("Apply error = %q, want both destination alpha.txt and quarantine filename %q", err.Error(), quarantineName)
	}
	if got := fix.readDisk(t, quarantineName); got != origContent {
		t.Fatalf("quarantined file %s = %q, want original %q", quarantineName, got, origContent)
	}

	rbErr := fix.service.Rollback(t.Context(), fix.op, func() error { return nil })
	if rbErr == nil {
		t.Fatal("Rollback succeeded despite remove restore failure")
	}
	if !fix.op.Pending {
		t.Fatal("op.Pending was cleared by Rollback")
	}
	if fix.op.Phase == sourcerewind.PhaseRolledBack {
		t.Fatalf("op.Phase = %s after Rollback, must not end as rolled back", fix.op.Phase)
	}
}

func TestRefusedRollbackFollowedBySecondRollbackDoesNotAdoptExternalFile(t *testing.T) {
	fix := newRecoveryFixture(t)
	fix.op.Files = fix.op.Files[:1]
	content := string(fix.op.Files[0].Expected.Content)
	fix.op.Files[0].Target.Path = "renamed.txt"
	fix.op.Files[0].Target.Content = fix.op.Files[0].Expected.Content
	fix.op.Files[0].Target.SHA256 = fix.op.Files[0].Expected.SHA256

	// Apply succeeds: alpha.txt is renamed to renamed.txt.
	testutil.FailErr(t, "apply rename", fix.service.Apply(t.Context(), fix.proj, fix.op, func() error { return nil }))
	if got := fix.readDisk(t, "renamed.txt"); got != content {
		t.Fatalf("renamed.txt = %q, want %q", got, content)
	}

	// An external writer creates alpha.txt with the exact same content before rollback.
	testutil.FailErr(t, "external write at alpha.txt",
		os.WriteFile(filepath.Join(fix.rootDir, "alpha.txt"), []byte(content), 0o644))

	// First rollback is refused (records SourceMutationFailed in journal).
	if err := fix.service.Rollback(t.Context(), fix.op, func() error { return nil }); err == nil {
		t.Fatal("first Rollback succeeded despite external file at alpha.txt")
	}

	// Second rollback (recoveringRollback == true) sees EffectReceiptFailed and
	// must NOT remove renamed.txt or adopt external alpha.txt.
	restarted := fix.restart(t)
	if err := restarted.Rollback(t.Context(), fix.op, func() error { return nil }); err == nil {
		t.Fatal("second Rollback succeeded despite external file at alpha.txt")
	}
	if got := fix.readDisk(t, "renamed.txt"); got != content {
		t.Fatalf("renamed.txt = %q, want ours preserved", got)
	}
	if got := fix.readDisk(t, "alpha.txt"); got != content {
		t.Fatalf("alpha.txt = %q, want external file preserved", got)
	}
}

func TestStopBetweenFinishAndSaveDoesNotRemoveOrAdoptExternalFile(t *testing.T) {
	fix := newRecoveryFixture(t)
	fix.op.Files = fix.op.Files[:1]
	content := string(fix.op.Files[0].Expected.Content)
	fix.op.Files[0].Target.Path = "renamed.txt"
	fix.op.Files[0].Target.Content = fix.op.Files[0].Expected.Content
	fix.op.Files[0].Target.SHA256 = fix.op.Files[0].Expected.SHA256

	// Simulate: PrepareEffect ran, external file with equal content occupied
	// renamed.txt, transition returned PublicationNotCommitted, Finish recorded
	// SourceMutationFailed, and process stopped BEFORE o.Pending=false was saved.
	fix.op.Phase = sourcerewind.PhaseApplying
	fix.op.Pending = true
	fix.op.Applied = 0
	effect, err := sourcerewind.BuildFileEffectForTest(fix.op, 0, false, 0)
	testutil.FailErr(t, "build rename effect", err)
	pending, err := fix.mutations.PrepareEffect(t.Context(), effect)
	testutil.FailErr(t, "prepare rename effect", err)
	testutil.FailErr(t, "external write at renamed.txt",
		os.WriteFile(filepath.Join(fix.rootDir, "renamed.txt"), []byte(content), 0o644))
	notCommitted := fseffect.PublicationNotCommitted
	_ = pending.Finish(t.Context(), &notCommitted, os.ErrExist)

	// Restarted Apply must NOT remove alpha.txt or adopt external renamed.txt.
	restarted := fix.restart(t)
	if err := restarted.Apply(t.Context(), fix.proj, fix.op, func() error { return nil }); err == nil {
		t.Fatal("restarted Apply succeeded despite failed receipt and external renamed.txt")
	}
	if got := fix.readDisk(t, "alpha.txt"); got != content {
		t.Fatalf("alpha.txt = %q, want ours preserved", got)
	}
	if got := fix.readDisk(t, "renamed.txt"); got != content {
		t.Fatalf("renamed.txt = %q, want external file preserved", got)
	}
}
