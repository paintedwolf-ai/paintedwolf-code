package project

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
)

type preparedCopyMutation int

const (
	copyUnchanged preparedCopyMutation = iota
	copyFileAdded
	copyFileEdited
)

func (m preparedCopyMutation) String() string {
	switch m {
	case copyUnchanged:
		return "unchanged"
	case copyFileAdded:
		return "file_added"
	case copyFileEdited:
		return "file_edited"
	default:
		return "unknown"
	}
}

type promotionMatrixAction int

const (
	actionCancel promotionMatrixAction = iota
	actionRunAgain
	actionStartAgain
)

func (a promotionMatrixAction) String() string {
	switch a {
	case actionCancel:
		return "cancel"
	case actionRunAgain:
		return "run_again"
	case actionStartAgain:
		return "start_again"
	default:
		return "unknown"
	}
}

type promotionInterruption struct {
	name            string
	initGit         bool
	needsDraftFiles bool
	committed       bool
	cancelRequested bool
	// setup leaves the store and filesystem at this interruption point and
	// returns the path where the prepared copy currently lives (or "" if
	// no copy exists yet on disk).
	setup func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) (copyDir string)
}

func promotionMatrixInterruptions() []promotionInterruption {
	stagePathOf := func(f *promotionCrashFixture) string {
		stage, _ := promotionPaths(f.projectID, f.destination)
		return stage
	}
	reservationPathOf := func(f *promotionCrashFixture) string {
		_, reservation := promotionPaths(f.projectID, f.destination)
		return reservation
	}
	gitStop := func(afterStaged, duringRemoval bool, stop error) func(*testing.T, *promotionCrashFixture, *SQLRegistry) string {
		return func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) string {
			t.Helper()
			init := func(_ context.Context, path string) error {
				if errors.Is(stop, os.ErrPermission) {
					return stop
				}
				testutil.FailErr(t, "create Git metadata", os.MkdirAll(filepath.Join(path, ".git", "objects"), 0o700))
				testutil.FailErr(t, "write Git head", os.WriteFile(filepath.Join(path, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o600))
				return stop
			}
			engine := NewPromotionEngine(&promotionWrites{Registry: reg, around: at(string(PromotionStaged), afterStaged, crash)}, init)
			want := stop
			if want == nil {
				want = errPromotionCrash
			}
			if _, err := engine.Run(t.Context(), f.projectID); !errors.Is(err, want) {
				t.Fatalf("interrupted Git save returned %v, want %v", err, want)
			}
			if duringRemoval {
				next := NewPromotionEngine(f.reopen(t), init)
				next.stageHooks = &stageTestHooks{removeTree: func(path string) error {
					testutil.FailErr(t, "remove one Git file", os.Remove(filepath.Join(path, ".git", "HEAD")))
					return errPromotionCrash
				}}
				if _, err := next.Run(t.Context(), f.projectID); !errors.Is(err, errPromotionCrash) {
					t.Fatalf("interrupted removal returned %v", err)
				}
			}
			return stagePathOf(f)
		}
	}
	return []promotionInterruption{
		{
			name: "queued/before_stage",
			setup: func(_ *testing.T, _ *promotionCrashFixture, _ *SQLRegistry) string {
				return ""
			},
		},
		{
			name:            "queued/half_finished_copy",
			needsDraftFiles: true,
			setup: func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) string {
				// Stop the real copy writer while writing the second file so a genuine
				// partial copy (completed idea.txt + in-progress notes/a.md) and host
				// stage record remain on disk.
				engine := NewPromotionEngine(reg, nil)
				engine.stageHooks = &stageTestHooks{
					afterChunk: func(rel string, _ int64) error {
						if rel == "notes/a.md" {
							return errPromotionCrash
						}
						return nil
					},
				}
				if _, err := engine.Run(t.Context(), f.projectID); !errors.Is(err, errPromotionCrash) {
					t.Fatalf("partial copy run error = %v want crash", err)
				}
				return stagePathOf(f)
			},
		},
		{
			name: "queued/complete_copy_before_staged_write",
			setup: func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) string {
				stopPromotionAt(t, f, reg, string(PromotionStaged), false)
				return stagePathOf(f)
			},
		},
		{name: "queued/failed_git_init", initGit: true, setup: gitStop(false, false, os.ErrPermission)},
		{name: "queued/interrupted_git_init", initGit: true, setup: gitStop(false, false, errPromotionCrash)},
		{name: "queued/complete_copy_with_init_git_before_staged_write", initGit: true, setup: gitStop(false, false, nil)},
		{name: "queued/partial_git_removal", initGit: true, setup: gitStop(false, true, nil)},
		{name: "staged/after_git_init", initGit: true, setup: gitStop(true, false, nil)},
		{
			name: "queued/interrupted_stage_with_reservation",
			setup: func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) string {
				stopPromotionAt(t, f, reg, string(PromotionStaged), false)
				testutil.FailErr(t, "move destination to reservation", os.Rename(f.destination, reservationPathOf(f)))
				return stagePathOf(f)
			},
		},
		{
			name: "staged/after_staged_write",
			setup: func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) string {
				stopPromotionAt(t, f, reg, string(PromotionStaged), true)
				return stagePathOf(f)
			},
		},
		{
			name: "staged/after_reserve_rename",
			setup: func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) string {
				stopPromotionAt(t, f, reg, string(PromotionStaged), true)
				testutil.FailErr(t, "reserve destination", os.Rename(f.destination, reservationPathOf(f)))
				return stagePathOf(f)
			},
		},
		{
			name: "staged/after_install_renames_before_installed_write",
			setup: func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) string {
				stopPromotionAt(t, f, reg, string(PromotionInstalled), false)
				return f.destination
			},
		},
		{
			name: "installed/after_installed_write",
			setup: func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) string {
				stopPromotionAt(t, f, reg, string(PromotionInstalled), true)
				return f.destination
			},
		},
		{
			name:            "installed/during_cancel_after_uninstall_rename",
			cancelRequested: true,
			setup: func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) string {
				stopPromotionAt(t, f, reg, string(PromotionInstalled), true)
				_, err := reg.RequestPromotionCancel(t.Context(), f.projectID)
				testutil.FailErr(t, "record cancel request", err)
				testutil.FailErr(t, "uninstall copy", os.Rename(f.destination, stagePathOf(f)))
				return stagePathOf(f)
			},
		},
		{
			name:            "installed/during_cancel_after_restore_rename",
			cancelRequested: true,
			setup: func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) string {
				stopPromotionAt(t, f, reg, string(PromotionInstalled), true)
				_, err := reg.RequestPromotionCancel(t.Context(), f.projectID)
				testutil.FailErr(t, "record cancel request", err)
				testutil.FailErr(t, "uninstall copy", os.Rename(f.destination, stagePathOf(f)))
				testutil.FailErr(t, "restore chosen folder", os.Rename(reservationPathOf(f), f.destination))
				return stagePathOf(f)
			},
		},
		{
			name:      "committed/after_commit_before_cleanup",
			committed: true,
			setup: func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) string {
				stopPromotionAt(t, f, reg, string(PromotionCommitted), true)
				return f.destination
			},
		},
	}
}

func TestPromotionCrashAndCancelMatrix(t *testing.T) {
	for _, point := range promotionMatrixInterruptions() {
		for _, draft := range []string{"files", "empty", "Finder"} {
			if point.needsDraftFiles && draft != "files" {
				continue
			}
			mutations := []preparedCopyMutation{copyUnchanged, copyFileAdded}
			if draft == "files" {
				mutations = append(mutations, copyFileEdited)
			}
			for _, mut := range mutations {
				for _, act := range []promotionMatrixAction{actionCancel, actionRunAgain, actionStartAgain} {
					name := point.name + "/" + draft + "/" + mut.String() + "/" + act.String()
					t.Run(name, func(t *testing.T) {
						runPromotionMatrixCell(t, point, draft, mut, act)
					})
				}
			}
		}
	}
}

func applyPreparedCopyMutation(t *testing.T, f *promotionCrashFixture, copyDir string, mut preparedCopyMutation) (rel, body string, mutated bool) {
	t.Helper()
	stage, _ := promotionPaths(f.projectID, f.destination)
	switch mut {
	case copyUnchanged:
		return "", "", false
	case copyFileAdded:
		targetDir := copyDir
		if targetDir == "" {
			targetDir = stage
			testutil.FailErr(t, "create user dir at stage path", os.MkdirAll(targetDir, 0o700))
		}
		rel, body = "user-note.txt", "keep me"
		testutil.FailErr(t, "add user file", os.WriteFile(filepath.Join(targetDir, rel), []byte(body), 0o600))
		return rel, body, true
	case copyFileEdited:
		targetDir := copyDir
		if targetDir == "" {
			targetDir = stage
			testutil.FailErr(t, "create user dir at stage path", os.MkdirAll(targetDir, 0o700))
		}
		rel, body = "idea.txt", "id"
		testutil.FailErr(t, "edit file in copy", os.WriteFile(filepath.Join(targetDir, rel), []byte(body), 0o600))
		return rel, body, true
	default:
		t.Fatalf("unknown mutation %v", mut)
		return "", "", false
	}
}

func assertPromotionMatrixInvariants(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry, userFileRel, userFileBody string, mutated bool) {
	t.Helper()
	if _, destErr := os.Lstat(f.destination); destErr != nil {
		stored, getErr := reg.GetPromotion(t.Context(), f.projectID)
		testutil.FailErr(t, "chosen folder missing must have promotion row", getErr)
		if _, resErr := os.Lstat(stored.ReservationPath); resErr != nil {
			t.Fatalf("chosen folder missing and reservation %q missing: %v", stored.ReservationPath, resErr)
		}
	}
	if !mutated {
		return
	}
	stage, _ := promotionPaths(f.projectID, f.destination)
	for _, dir := range []string{stage, f.destination} {
		if data, readErr := os.ReadFile(filepath.Join(dir, userFileRel)); readErr == nil && string(data) == userFileBody {
			return
		}
	}
	t.Fatalf("user file %q with body %q was lost", userFileRel, userFileBody)
}

func runPromotionMatrixCell(t *testing.T, point promotionInterruption, draft string, mut preparedCopyMutation, act promotionMatrixAction) {
	t.Helper()
	f, reg := newPromotionCrashFixtureWithGit(t, point.initGit)
	if draft != "files" {
		leaveOnlyFinderMetadata(t, f.source)
		if draft == "empty" {
			testutil.FailErr(t, "empty draft", os.Remove(filepath.Join(f.source, fseffect.FinderFile)))
		}
		var err error
		f.digest, err = workspace.TreeSHA256(t.Context(), f.source)
		testutil.FailErr(t, "hash starting draft", err)
	}
	chosenID, err := fspath.EntryIdentity(f.destination)
	testutil.FailErr(t, "identify chosen folder", err)

	copyDir := point.setup(t, f, reg)
	reg = f.reopen(t)
	stage, _ := promotionPaths(f.projectID, f.destination)
	userFileRel, userFileBody, mutated := applyPreparedCopyMutation(t, f, copyDir, mut)

	var initGitFn func(context.Context, string) error
	if point.initGit {
		initGitFn = func(_ context.Context, path string) error {
			return os.MkdirAll(filepath.Join(path, ".git", "objects"), 0o700)
		}
	}
	engine := NewPromotionEngine(reg, initGitFn)

	if point.committed {
		if act == actionCancel {
			_, err := engine.Cancel(t.Context(), f.projectID)
			assertCancelRefusedCommitted(t, f, reg, err)
		} else {
			p, err := engine.Run(t.Context(), f.projectID)
			testutil.FailErr(t, "finish committed cleanup", err)
			if p.IsDraft || p.Promotion != nil {
				t.Fatalf("committed project after run = %#v", p)
			}
		}
		if draft == "files" && mutated {
			kept := promotedDraftRemovalPath(f.source)
			if got, err := workspace.TreeSHA256(t.Context(), kept); err != nil || got != f.digest {
				t.Fatalf("draft not preserved when saved folder changed: digest=%q err=%v", got, err)
			}
			reopened := f.reopen(t)
			afterRestart, err := reopened.Get(t.Context(), f.projectID)
			testutil.FailErr(t, "get project after restart", err)
			if afterRestart.IsDraft || afterRestart.Promotion != nil || !SamePath(afterRestart.LeftoverDraft, kept) {
				t.Fatalf("after restart: isDraft=%t promotion=%#v leftover=%q want %q", afterRestart.IsDraft, afterRestart.Promotion, afterRestart.LeftoverDraft, kept)
			}
			if _, err := NewPromotionEngine(reopened, initGitFn).Run(t.Context(), f.projectID); !errors.Is(err, ErrPromotionNotFound) {
				t.Fatalf("run after restart error = %v want ErrPromotionNotFound", err)
			}
		}
		assertPromotionMatrixInvariants(t, f, reg, userFileRel, userFileBody, mutated)
		return
	}

	switch act {
	case actionCancel:
		_, err := engine.Cancel(t.Context(), f.projectID)
		assertPromotionMatrixInvariants(t, f, reg, userFileRel, userFileBody, mutated)
		if !mutated {
			testutil.FailErr(t, "cancel unchanged copy", err)
			assertCanceledDraft(t, f, reg)
			if got, err := workspace.TreeSHA256(t.Context(), f.source); err != nil || got != f.digest {
				t.Fatalf("draft after cancel = %q, %v, want %q", got, err, f.digest)
			}
			restoredID, idErr := fspath.EntryIdentity(f.destination)
			testutil.FailErr(t, "identify restored folder", idErr)
			if restoredID != chosenID {
				t.Fatalf("restored folder identity = %q want %q", restoredID, chosenID)
			}
			return
		}
		if err == nil {
			t.Fatal("cancel deleted a modified prepared copy")
		}
		p, getErr := reg.Get(t.Context(), f.projectID)
		testutil.FailErr(t, "get project after refused cancel", getErr)
		if p.Promotion == nil || !p.Promotion.CancelRequested || p.LeftoverDraft != stage {
			t.Fatalf("refused cancel state: promotion=%#v leftover=%q want stage=%q", p.Promotion, p.LeftoverDraft, stage)
		}
		restoredID, idErr := fspath.EntryIdentity(f.destination)
		testutil.FailErr(t, "identify restored folder", idErr)
		if restoredID != chosenID {
			t.Fatalf("restored folder identity = %q want %q", restoredID, chosenID)
		}
		testutil.FailErr(t, "remove named leftover copy", os.RemoveAll(p.LeftoverDraft))
		_, err = engine.Run(t.Context(), f.projectID)
		testutil.FailErr(t, "finish cancel after clearing copy", err)
		assertCanceledDraft(t, f, reg)

	case actionRunAgain:
		p, err := engine.Run(t.Context(), f.projectID)
		assertPromotionMatrixInvariants(t, f, reg, userFileRel, userFileBody, mutated)
		if !mutated {
			testutil.FailErr(t, "run again on unchanged copy", err)
			if point.cancelRequested {
				assertCanceledDraft(t, f, reg)
				return
			}
			if p.IsDraft || p.Promotion != nil {
				t.Fatalf("resumed project = %#v", p)
			}
			if !point.initGit {
				f.requireInstalled(t, p)
			} else if info, err := os.Stat(filepath.Join(f.destination, ".git", "objects")); err != nil || !info.IsDir() {
				t.Fatalf("missing Git objects directory after save: %v", err)
			}
			return
		}
		if err == nil {
			t.Fatal("run accepted or deleted a modified prepared copy")
		}
		got, getErr := reg.Get(t.Context(), f.projectID)
		testutil.FailErr(t, "get project after refused run", getErr)
		if got.Promotion == nil || got.Promotion.RecoveryCode != PromotionRecoveryStepFailed {
			t.Fatalf("refused run state: promotion=%#v", got.Promotion)
		}
		if _, stErr := os.Lstat(stage); stErr == nil && got.LeftoverDraft != stage {
			t.Fatalf("leftover draft = %q want %q", got.LeftoverDraft, stage)
		}

	case actionStartAgain:
		_, err := engine.Cancel(t.Context(), f.projectID)
		assertPromotionMatrixInvariants(t, f, reg, userFileRel, userFileBody, mutated)
		if mutated {
			if err == nil {
				t.Fatal("cancel before start again deleted modified copy")
			}
			p, getErr := reg.Get(t.Context(), f.projectID)
			testutil.FailErr(t, "get project", getErr)
			if p.LeftoverDraft != stage {
				t.Fatalf("leftover draft = %q want %q", p.LeftoverDraft, stage)
			}
			testutil.FailErr(t, "remove named leftover copy", os.RemoveAll(p.LeftoverDraft))
			_, err = engine.Cancel(t.Context(), f.projectID)
			testutil.FailErr(t, "finish cancel", err)
		} else {
			testutil.FailErr(t, "cancel before start again", err)
		}
		assertCanceledDraft(t, f, reg)
		_, err = engine.Create(t.Context(), f.projectID, f.destination, point.initGit)
		testutil.FailErr(t, "start promotion again", err)
		p, err := engine.Run(t.Context(), f.projectID)
		testutil.FailErr(t, "run fresh promotion", err)
		if p.IsDraft || p.Promotion != nil {
			t.Fatalf("fresh promotion result = %#v", p)
		}
		if !point.initGit {
			f.requireInstalled(t, p)
		}
	}
}

func newPromotionCrashFixtureWithGit(t *testing.T, initGit bool) (*promotionCrashFixture, *SQLRegistry) {
	t.Helper()
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	ctx := t.Context()
	f := &promotionCrashFixture{dbPath: filepath.Join(t.TempDir(), "store.db"), destination: t.TempDir()}
	f.store = testdbfixture.OpenPath(t, f.dbPath)
	reg := NewSQLRegistry(f.store)
	p, err := reg.Create(ctx, CreateParams{Draft: true})
	testutil.FailErr(t, "create draft", err)
	f.projectID, f.source = p.ID, p.Roots[0].Path
	testutil.FailErr(t, "write nested draft folder", os.MkdirAll(filepath.Join(f.source, "notes", "deep"), 0o700))
	for name, body := range map[string]string{"idea.txt": "idea", "notes/a.md": "a", "notes/deep/b.md": "b"} {
		testutil.FailErr(t, "write draft", os.WriteFile(filepath.Join(f.source, name), []byte(body), 0o600))
	}
	f.digest, err = workspace.TreeSHA256(ctx, f.source)
	testutil.FailErr(t, "hash draft", err)
	_, err = NewPromotionEngine(reg, nil).Create(ctx, p.ID, f.destination, initGit)
	testutil.FailErr(t, "create promotion", err)
	return f, reg
}

func TestToAPIDerivesWaitingForFromCancelRequestedFirst(t *testing.T) {
	p := &Project{
		ID:      "p-1",
		IsDraft: true,
		Promotion: &Promotion{
			ProjectID:       "p-1",
			DestinationPath: "/tmp/dest",
			Phase:           PromotionStaged,
			CancelRequested: true,
			RecoveryCode:    PromotionRecoveryStepFailed,
			Outcome:         PromotionOutcome{WaitingFor: PromotionWaitChat},
		},
	}
	wireProject := ToAPI(p)
	if wireProject.Promotion == nil {
		t.Fatal("expected wire promotion")
	}
	if wireProject.Promotion.WaitingFor != "" {
		t.Fatalf("waiting_for = %q want empty once cancel is requested", wireProject.Promotion.WaitingFor)
	}
	if wireProject.Promotion.RecoveryCode != string(PromotionRecoveryStepFailed) {
		t.Fatalf("recovery_code = %q want %q", wireProject.Promotion.RecoveryCode, PromotionRecoveryStepFailed)
	}
}

// TestPromotionCancelWithReservationGoneAtEachPhase verifies that:
//   - At queued and at staged before the first rename, deleting or replacing
//     the empty chosen folder does NOT block cancel (nothing was ever installed).
//   - From staged on once neither reservation nor prepared copy exists (so the
//     installed copy may lie in the chosen folder), cancel refuses if the chosen
//     folder's identity is not back, keeping record and files and naming the
//     folder — both directly and after a restart.
func TestPromotionCancelWithReservationGoneAtEachPhase(t *testing.T) {
	cases := []struct {
		name           string
		committed      bool
		expectCanceled bool
		setup          func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) (preservedDir string)
	}{
		{
			name:           "queued/chosen_folder_deleted",
			expectCanceled: true,
			setup: func(t *testing.T, f *promotionCrashFixture, _ *SQLRegistry) string {
				testutil.FailErr(t, "delete chosen folder", os.Remove(f.destination))
				return ""
			},
		},
		{
			name:           "queued/chosen_folder_replaced",
			expectCanceled: true,
			setup: func(t *testing.T, f *promotionCrashFixture, _ *SQLRegistry) string {
				testutil.FailErr(t, "remove chosen folder", os.Remove(f.destination))
				testutil.FailErr(t, "replace chosen folder", os.Mkdir(f.destination, 0o700))
				testutil.FailErr(t, "write user file in replacement", os.WriteFile(filepath.Join(f.destination, "theirs.txt"), []byte("keep"), 0o600))
				return f.destination
			},
		},
		{
			name:           "staged/before_first_rename_chosen_folder_deleted",
			expectCanceled: true,
			setup: func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) string {
				stopPromotionAt(t, f, reg, string(PromotionStaged), true)
				testutil.FailErr(t, "delete chosen folder", os.Remove(f.destination))
				return ""
			},
		},
		{
			name:           "staged/before_first_rename_chosen_folder_replaced",
			expectCanceled: true,
			setup: func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) string {
				stopPromotionAt(t, f, reg, string(PromotionStaged), true)
				testutil.FailErr(t, "remove chosen folder", os.Remove(f.destination))
				testutil.FailErr(t, "replace chosen folder", os.Mkdir(f.destination, 0o700))
				testutil.FailErr(t, "write user file in replacement", os.WriteFile(filepath.Join(f.destination, "theirs.txt"), []byte("keep"), 0o600))
				return f.destination
			},
		},
		{
			name: "staged/after_install_renames_reservation_gone",
			setup: func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) string {
				stopPromotionAt(t, f, reg, string(PromotionInstalled), false)
				_, reservation := promotionPaths(f.projectID, f.destination)
				testutil.FailErr(t, "move reservation away", os.Rename(reservation, filepath.Join(t.TempDir(), "moved-chosen")))
				return f.destination
			},
		},
		{
			name: "installed/reservation_gone",
			setup: func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) string {
				stopPromotionAt(t, f, reg, string(PromotionInstalled), true)
				_, reservation := promotionPaths(f.projectID, f.destination)
				testutil.FailErr(t, "move reservation away", os.Rename(reservation, filepath.Join(t.TempDir(), "moved-chosen")))
				return f.destination
			},
		},
		{
			name:      "committed/reservation_gone",
			committed: true,
			setup: func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) string {
				stopPromotionAt(t, f, reg, string(PromotionCommitted), true)
				_, reservation := promotionPaths(f.projectID, f.destination)
				testutil.FailErr(t, "move reservation away", os.Rename(reservation, filepath.Join(t.TempDir(), "moved-chosen")))
				return f.destination
			},
		},
	}

	for _, tc := range cases {
		for _, afterRestart := range []bool{false, true} {
			mode := "cancel"
			if afterRestart {
				mode = "cancel_after_restart"
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				f, reg := newPromotionCrashFixture(t)
				preservedDir := tc.setup(t, f, reg)
				if afterRestart {
					reg = f.reopen(t)
				}
				engine := NewPromotionEngine(reg, nil)
				p, err := engine.Cancel(t.Context(), f.projectID)
				if tc.committed {
					assertCancelRefusedCommitted(t, f, reg, err)
					return
				}
				if tc.expectCanceled {
					testutil.FailErr(t, "cancel without installed copy", err)
					if !p.IsDraft || p.Promotion != nil || p.LeftoverDraft != "" {
						t.Fatalf("canceled project = %#v want clean draft", p)
					}
					if preservedDir != "" {
						if got, readErr := os.ReadFile(filepath.Join(preservedDir, "theirs.txt")); readErr != nil || string(got) != "keep" {
							t.Fatalf("replacement folder user file = %q err=%v", got, readErr)
						}
					}
					return
				}
				if err == nil {
					t.Fatal("cancel reported success when chosen folder was not back in place")
				}
				if !strings.Contains(err.Error(), f.destination) {
					t.Fatalf("cancel error %q does not name chosen folder %q", err.Error(), f.destination)
				}
				reg = f.reopen(t)
				stored, getErr := reg.GetPromotion(t.Context(), f.projectID)
				testutil.FailErr(t, "promotion record must remain", getErr)
				if !stored.CancelRequested || stored.RecoveryCode != PromotionRecoveryStepFailed {
					t.Fatalf("stored promotion = %#v want cancel_requested=true recovery_code=step_failed", stored)
				}
				if got, readErr := os.ReadFile(filepath.Join(preservedDir, "idea.txt")); readErr != nil || string(got) != "idea" {
					t.Fatalf("preserved copy at %q was lost or altered: got=%q err=%v", preservedDir, got, readErr)
				}
				_, retryErr := NewPromotionEngine(reg, nil).Run(t.Context(), f.projectID)
				if retryErr == nil || !strings.Contains(retryErr.Error(), f.destination) {
					t.Fatalf("retry after restart error = %v want error naming %q", retryErr, f.destination)
				}
			})
		}
	}
}
