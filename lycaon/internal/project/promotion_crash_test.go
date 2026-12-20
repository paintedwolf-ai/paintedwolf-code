package project

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
)

var errPromotionCrash = errors.New("process stopped")

// crashingRegistry completes a fixed number of durable promotion writes and
// then behaves like a stopped process: every later call fails without effect.
type crashingRegistry struct {
	Registry
	remaining int
	stopped   bool
}

func (r *crashingRegistry) durable(write func() error) error {
	if r.stopped {
		return errPromotionCrash
	}
	if err := write(); err != nil {
		return err
	}
	r.remaining--
	if r.remaining == 0 {
		r.stopped = true
		return errPromotionCrash
	}
	return nil
}

func (r *crashingRegistry) Get(ctx context.Context, id string) (*Project, error) {
	if r.stopped {
		return nil, errPromotionCrash
	}
	return r.Registry.Get(ctx, id)
}

func (r *crashingRegistry) GetPromotion(ctx context.Context, id string) (*Promotion, error) {
	if r.stopped {
		return nil, errPromotionCrash
	}
	return r.Registry.GetPromotion(ctx, id)
}

func (r *crashingRegistry) AdvancePromotion(ctx context.Context, id string, from, to PromotionPhase, source, manifest string, recoveryCode PromotionRecoveryCode, lastError string) (*Promotion, error) {
	var out *Promotion
	err := r.durable(func() (err error) {
		out, err = r.Registry.AdvancePromotion(ctx, id, from, to, source, manifest, recoveryCode, lastError)
		return err
	})
	return out, err
}

func (r *crashingRegistry) RecordPromotionDraftIdentity(ctx context.Context, id, identity string) error {
	return r.durable(func() error { return r.Registry.RecordPromotionDraftIdentity(ctx, id, identity) })
}

func (r *crashingRegistry) MarkPromotionDraftMoved(ctx context.Context, id string) error {
	return r.durable(func() error { return r.Registry.MarkPromotionDraftMoved(ctx, id) })
}

func (r *crashingRegistry) CommitPromotion(ctx context.Context, id string) (*Project, error) {
	var out *Project
	err := r.durable(func() (err error) {
		out, err = r.Registry.CommitPromotion(ctx, id)
		return err
	})
	return out, err
}

func (r *crashingRegistry) DeletePromotion(ctx context.Context, id string, residual *PromotionResidual) error {
	return r.durable(func() error { return r.Registry.DeletePromotion(ctx, id, residual) })
}

type failDeletePromotionRegistry struct {
	Registry
}

func (r *failDeletePromotionRegistry) DeletePromotion(context.Context, string, *PromotionResidual) error {
	return errPromotionCrash
}

type promotionCrashFixture struct {
	dbPath      string
	projectID   string
	source      string
	destination string
	digest      string
}

func unlockTree(root string) error {
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil || !entry.IsDir() {
			return err
		}
		return os.Chmod(path, 0o700)
	})
}

func newPromotionCrashFixture(t *testing.T, lockBeforeStage func(source string) string) (*promotionCrashFixture, *SQLRegistry) {
	t.Helper()
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	ctx := t.Context()
	f := &promotionCrashFixture{dbPath: filepath.Join(t.TempDir(), "store.db"), destination: t.TempDir()}
	sqlDB, err := db.Open(f.dbPath)
	testutil.FailErr(t, "open store", err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	reg := NewSQLRegistry(sqlDB)
	p, err := reg.Create(ctx, CreateParams{Draft: true})
	testutil.FailErr(t, "create draft", err)
	f.projectID, f.source = p.ID, p.Roots[0].Path
	testutil.FailErr(t, "write nested draft folder", os.MkdirAll(filepath.Join(f.source, "notes", "deep"), 0o700))
	for name, body := range map[string]string{"idea.txt": "idea", "notes/a.md": "a", "notes/deep/b.md": "b"} {
		testutil.FailErr(t, "write draft", os.WriteFile(filepath.Join(f.source, name), []byte(body), 0o600))
	}
	if lockBeforeStage != nil {
		testutil.FailErr(t, "lock before stage", os.Chmod(lockBeforeStage(f.source), 0o500))
		t.Cleanup(func() {
			_ = unlockTree(filepath.Dir(f.source))
			_ = unlockTree(f.destination)
		})
	}
	f.digest, err = workspace.TreeSHA256(ctx, f.source)
	testutil.FailErr(t, "hash draft", err)
	_, err = NewPromotionEngine(reg, nil).Create(ctx, p.ID, f.destination, false)
	testutil.FailErr(t, "create promotion", err)
	return f, reg
}

// restart reopens the store and recovers every durable intent, as boot does.
func (f *promotionCrashFixture) restart(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	sqlDB, err := db.Open(f.dbPath)
	testutil.FailErr(t, "reopen store", err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	reg := NewSQLRegistry(sqlDB)
	promotions, err := reg.ListPromotions(ctx)
	testutil.FailErr(t, "list promotions", err)
	for _, promotion := range promotions {
		_, err := NewPromotionEngine(reg, nil).Run(ctx, promotion.ProjectID)
		testutil.FailErr(t, "recover promotion", err)
	}
	p, err := reg.Get(ctx, f.projectID)
	testutil.FailErr(t, "read project", err)
	if p.IsDraft || p.Promotion != nil || len(p.Roots) != 1 || !SamePath(p.Roots[0].Path, f.destination) {
		t.Fatalf("recovered project = %#v", p)
	}
	installed, err := workspace.TreeSHA256(ctx, f.destination)
	testutil.FailErr(t, "hash destination", err)
	if installed != f.digest {
		t.Fatalf("destination digest = %s want %s", installed, f.digest)
	}
	stage, reservation := promotionPaths(f.projectID, f.destination)
	for _, leftover := range []string{f.source, promotedDraftRemovalPath(f.source), stage, reservation} {
		if _, err := os.Lstat(leftover); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s remains after recovery: %v", leftover, err)
		}
	}
}

func TestPromotionRestartsAfterCrashAtEveryDurableWrite(t *testing.T) {
	for writes, crashed := 1, true; crashed; writes++ {
		t.Run(fmt.Sprintf("after %d durable writes", writes), func(t *testing.T) {
			f, reg := newPromotionCrashFixture(t, nil)
			_, err := NewPromotionEngine(&crashingRegistry{Registry: reg, remaining: writes}, nil).Run(t.Context(), f.projectID)
			crashed = errors.Is(err, errPromotionCrash)
			if err != nil && !crashed {
				t.Fatalf("promotion failed before the crash: %v", err)
			}
			f.restart(t)
		})
	}
}

func TestPromotionRestartsAfterDraftCleanupFails(t *testing.T) {
	for _, fault := range []struct {
		name              string
		lockBeforeStage   func(source string) string
		lockBeforeCleanup func(f *promotionCrashFixture) string
	}{
		{
			name:              "draft parent",
			lockBeforeCleanup: func(f *promotionCrashFixture) string { return filepath.Dir(f.source) },
		},
		{
			name:            "draft subfolder",
			lockBeforeStage: func(source string) string { return filepath.Join(source, "notes", "deep") },
		},
	} {
		t.Run(fault.name, func(t *testing.T) {
			f, reg := newPromotionCrashFixture(t, fault.lockBeforeStage)
			engine := NewPromotionEngine(reg, nil)
			for _, phase := range []PromotionPhase{PromotionQueued, PromotionStaged, PromotionInstalled} {
				promotion, err := reg.GetPromotion(t.Context(), f.projectID)
				testutil.FailErr(t, "read promotion", err)
				if promotion.Phase != phase {
					t.Fatalf("phase = %s want %s", promotion.Phase, phase)
				}
				switch phase {
				case PromotionQueued:
					err = engine.stage(t.Context(), promotion)
				case PromotionStaged:
					err = engine.install(t.Context(), promotion)
				case PromotionInstalled:
					_, err = engine.commit(t.Context(), promotion)
				case PromotionCommitted:
					t.Fatalf("unexpected phase %s before cleanup", phase)
				}
				testutil.FailErr(t, "advance "+string(phase), err)
			}
			if fault.lockBeforeCleanup != nil {
				locked := fault.lockBeforeCleanup(f)
				testutil.FailErr(t, "lock "+fault.name, os.Chmod(locked, 0o500))
				t.Cleanup(func() { _ = unlockTree(filepath.Dir(f.source)) })
			}
			_, err := engine.Run(t.Context(), f.projectID)
			// Cleanup may have moved the locked folder, so unlock every draft folder.
			testutil.FailErr(t, "unlock "+fault.name, unlockTree(filepath.Dir(f.source)))
			if !errors.Is(err, os.ErrPermission) {
				t.Fatalf("cleanup error = %v want permission denied", err)
			}
			var stepErr *PromotionStepError
			if !errors.As(err, &stepErr) || stepErr.Phase != PromotionCommitted || stepErr.Code != PromotionRecoveryCleanupFailed {
				t.Fatalf("step error = %#v want committed/cleanup_failed", err)
			}
			stopped, err := reg.Get(t.Context(), f.projectID)
			testutil.FailErr(t, "read stopped project", err)
			if wireProj := ToAPI(stopped); wireProj.Promotion == nil || wireProj.Promotion.Phase != string(PromotionCommitted) || wireProj.Promotion.RecoveryCode != string(PromotionRecoveryCleanupFailed) {
				t.Fatalf("wire promotion = %#v", wireProj.Promotion)
			}
			f.restart(t)
		})
	}
}

func advanceToCommitted(t *testing.T, reg *SQLRegistry, engine *PromotionEngine, projectID string) {
	t.Helper()
	for _, phase := range []PromotionPhase{PromotionQueued, PromotionStaged, PromotionInstalled} {
		promotion, err := reg.GetPromotion(t.Context(), projectID)
		testutil.FailErr(t, "read promotion", err)
		if promotion.Phase != phase {
			t.Fatalf("phase = %s want %s", promotion.Phase, phase)
		}
		switch phase {
		case PromotionQueued:
			err = engine.stage(t.Context(), promotion)
		case PromotionStaged:
			err = engine.install(t.Context(), promotion)
		case PromotionInstalled:
			_, err = engine.commit(t.Context(), promotion)
		case PromotionCommitted:
			t.Fatalf("unexpected phase %s before cleanup", phase)
		}
		testutil.FailErr(t, "advance "+string(phase), err)
	}
}

func pathWithinRoot(root, target string) bool {
	rel, err := filepath.Rel(fspath.CanonicalPath(root), fspath.CanonicalPath(target))
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func TestPromotionRemovalPathOutsideAgentConfinement(t *testing.T) {
	admissiontest.Enable(t)
	f, _ := newPromotionCrashFixture(t, nil)
	dataDir := filepath.Dir(filepath.Dir(f.source))
	t.Setenv(configdir.EnvConfigDir, dataDir)
	removal := promotedDraftRemovalPath(f.source)
	siblingDraft := filepath.Join(filepath.Dir(f.source), "other-draft")
	testutil.FailErr(t, "create sibling draft", os.MkdirAll(siblingDraft, 0o700))
	testutil.FailErr(t, "create promoted destination", os.MkdirAll(f.destination, 0o700))
	scratch := enginepaths.SessionScratchUnder(dataDir, "session-1")
	testutil.FailErr(t, "create session scratch", os.MkdirAll(scratch, 0o700))
	action, err := confine.NewActionWorkspace()
	testutil.FailErr(t, "create action workspace", err)
	t.Cleanup(func() { _ = os.RemoveAll(action.Path()) })

	for _, tc := range []struct {
		name string
		root string
	}{
		{name: "draft root", root: f.source},
		{name: "promoted destination", root: f.destination},
		{name: "sibling draft root", root: siblingDraft},
	} {
		c, applied := confine.DefaultConfinement(confine.Request{
			ProjectID:          f.projectID,
			Roots:              []string{tc.root},
			SessionScratchRoot: scratch,
			ActionWorkspace:    action,
		})
		if !applied || c == nil {
			t.Fatalf("default confinement was not applied for %s", tc.name)
		}
		granted := append(slices.Clone(c.GrantedWriteRoots), c.Workspaces.Action.Path())
		writeRoots, err := confine.WriteRootsForBoundary(c.Roots, granted, c.Workspaces.SessionScratch)
		testutil.FailErr(t, "compute write roots for "+tc.name, err)
		for _, root := range writeRoots {
			if pathWithinRoot(root, removal) {
				t.Fatalf("removal path %s is reachable under %s write root %s", removal, tc.name, root)
			}
		}
	}
	if !confine.ControlPlaneWriteDenied(fspath.CanonicalPath(dataDir)) {
		t.Fatalf("control-plane data dir %s is not denied by control-plane write floor", dataDir)
	}
	if denied, ok := confine.DefaultConfinement(confine.Request{
		ProjectID:         f.projectID,
		Roots:             []string{f.source},
		GrantedWriteRoots: []string{dataDir},
	}); ok || denied != nil {
		t.Fatalf("confinement admitted write grant %s reaching control-plane data dir", dataDir)
	}
}

func countTreeEntries(t *testing.T, root string) int {
	t.Helper()
	count := 0
	testutil.FailErr(t, "count tree entries", filepath.WalkDir(root, func(_ string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		count++
		return nil
	}))
	return count
}

func TestPromotionRestartsAfterCrashBetweenRemovalDeletions(t *testing.T) {
	probeFixture, _ := newPromotionCrashFixture(t, nil)
	expectedEntries := countTreeEntries(t, probeFixture.source)
	if expectedEntries < 4 {
		t.Fatalf("fixture entries = %d want at least 4", expectedEntries)
	}
	injected := 0
	for k := 0; k < expectedEntries; k++ {
		t.Run(fmt.Sprintf("before deletion %d of %d", k+1, expectedEntries), func(t *testing.T) {
			f, reg := newPromotionCrashFixture(t, nil)
			if got := countTreeEntries(t, f.source); got != expectedEntries {
				t.Fatalf("fixture entries = %d want %d", got, expectedEntries)
			}
			engine := NewPromotionEngine(reg, nil)
			advanceToCommitted(t, reg, engine, f.projectID)
			remaining := k
			engine.beforeRemoveEntry = func(string) error {
				if remaining == 0 {
					return errPromotionCrash
				}
				remaining--
				return nil
			}
			_, err := engine.Run(t.Context(), f.projectID)
			if !errors.Is(err, errPromotionCrash) {
				t.Fatalf("expected injected crash before deletion %d, got %v", k+1, err)
			}
			injected++
			if _, statErr := os.Lstat(f.source); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("draft source still exists after rename: %v", statErr)
			}
			if _, statErr := os.Lstat(promotedDraftRemovalPath(f.source)); statErr != nil {
				t.Fatalf("removal tree missing after partial deletion crash: %v", statErr)
			}
			f.restart(t)
		})
	}
	if injected != expectedEntries {
		t.Fatalf("injected crashes = %d want %d", injected, expectedEntries)
	}
}

func TestPromotionRestartsWhenDraftRecreatedAfterRename(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode string
	}{
		{name: "after rename before deletion", mode: "before_delete"},
		{name: "after removal before intent delete", mode: "before_intent_delete"},
		{name: "during uninterrupted cleanup", mode: "uninterrupted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, reg := newPromotionCrashFixture(t, nil)
			engine := NewPromotionEngine(reg, nil)
			advanceToCommitted(t, reg, engine, f.projectID)
			recreated := filepath.Join(f.source, "recreated.txt")
			recreateDraft := func() {
				testutil.FailErr(t, "recreate draft dir", os.MkdirAll(f.source, 0o700))
				testutil.FailErr(t, "write recreated draft", os.WriteFile(recreated, []byte("unowned"), 0o600))
			}

			var p *Project
			switch tc.mode {
			case "before_delete":
				engine.beforeRemoveEntry = func(string) error { return errPromotionCrash }
				_, err := engine.Run(t.Context(), f.projectID)
				if !errors.Is(err, errPromotionCrash) {
					t.Fatalf("cleanup error = %v want crash", err)
				}
				recreateDraft()
			case "before_intent_delete":
				// Let RecordPromotionDraftIdentity, MarkPromotionDraftMoved, and tree
				// removal complete, then crash DeletePromotion before clearing the intent.
				crashing := &failDeletePromotionRegistry{Registry: reg}
				_, err := NewPromotionEngine(crashing, nil).Run(t.Context(), f.projectID)
				if !errors.Is(err, errPromotionCrash) {
					t.Fatalf("cleanup error = %v want crash", err)
				}
				if _, statErr := os.Lstat(promotedDraftRemovalPath(f.source)); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("removal tree should be deleted before DeletePromotion crash: %v", statErr)
				}
				recreateDraft()
			case "uninterrupted":
				doneRecreate := false
				engine.beforeRemoveEntry = func(string) error {
					if !doneRecreate {
						doneRecreate = true
						recreateDraft()
					}
					return nil
				}
				var err error
				p, err = engine.Run(t.Context(), f.projectID)
				testutil.FailErr(t, "uninterrupted cleanup with recreated draft", err)
			}

			sqlDB, err := db.Open(f.dbPath)
			testutil.FailErr(t, "reopen store", err)
			t.Cleanup(func() { _ = sqlDB.Close() })
			reopened := NewSQLRegistry(sqlDB)
			if tc.mode != "uninterrupted" {
				promotions, err := reopened.ListPromotions(t.Context())
				testutil.FailErr(t, "list promotions", err)
				if len(promotions) != 1 {
					t.Fatalf("pending promotions = %d want 1", len(promotions))
				}
				p, err = NewPromotionEngine(reopened, nil).Run(t.Context(), f.projectID)
				testutil.FailErr(t, "recover promotion", err)
			}
			if p.IsDraft || p.Promotion != nil {
				t.Fatalf("recovered project still active: %#v", p)
			}
			if p.PromotionResidual == nil || p.PromotionResidual.Code != PromotionResidualUnownedDraft || !SamePath(p.PromotionResidual.Path, f.source) {
				t.Fatalf("promotion residual = %#v", p.PromotionResidual)
			}
			wireProj := ToAPI(p)
			if wireProj.PromotionResidual == nil || wireProj.PromotionResidual.Code != string(PromotionResidualUnownedDraft) || !SamePath(wireProj.PromotionResidual.Path, f.source) {
				t.Fatalf("wire promotion residual = %#v", wireProj.PromotionResidual)
			}
			got, err := os.ReadFile(recreated)
			testutil.FailErr(t, "read recreated draft", err)
			if string(got) != "unowned" {
				t.Fatalf("recreated draft content = %q want unowned", got)
			}
			if _, err := os.Lstat(promotedDraftRemovalPath(f.source)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("removal tree still present: %v", err)
			}
			remainingPromotions, err := reopened.ListPromotions(t.Context())
			testutil.FailErr(t, "list promotions on second boot", err)
			if len(remainingPromotions) != 0 {
				t.Fatalf("second boot still has %d pending promotions", len(remainingPromotions))
			}
		})
	}
}

type failMarkMovedRegistry struct {
	Registry
}

func (r *failMarkMovedRegistry) MarkPromotionDraftMoved(context.Context, string) error {
	return errPromotionCrash
}

func TestPromotionRestartsAfterCrashBetweenRenameAndMoveConfirmation(t *testing.T) {
	f, reg := newPromotionCrashFixture(t, nil)
	engine := NewPromotionEngine(reg, nil)
	advanceToCommitted(t, reg, engine, f.projectID)

	// RecordPromotionDraftIdentity commits and RenameGuarded moves the draft,
	// then MarkPromotionDraftMoved crashes before DraftMoved is persisted.
	_, err := NewPromotionEngine(&failMarkMovedRegistry{Registry: reg}, nil).Run(t.Context(), f.projectID)
	if !errors.Is(err, errPromotionCrash) {
		t.Fatalf("cleanup error = %v want crash", err)
	}
	stored, err := reg.GetPromotion(t.Context(), f.projectID)
	testutil.FailErr(t, "read promotion after rename crash", err)
	if stored.DraftMoved || stored.DraftIdentity == "" {
		t.Fatalf("stored promotion = %#v want DraftMoved=false and non-empty DraftIdentity", stored)
	}
	if _, statErr := os.Lstat(promotedDraftRemovalPath(f.source)); statErr != nil {
		t.Fatalf("removal tree missing after rename: %v", statErr)
	}
	f.restart(t)
}

func TestPromotionDraftIdentityPersistsAcrossInterruptedRename(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replace bool
	}{
		{name: "original directory", replace: false},
		{name: "byte-identical replacement", replace: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, reg := newPromotionCrashFixture(t, nil)
			engine := NewPromotionEngine(reg, nil)
			advanceToCommitted(t, reg, engine, f.projectID)

			// remaining=1 commits RecordPromotionDraftIdentity and crashes before RenameGuarded.
			crashing := &crashingRegistry{Registry: reg, remaining: 1}
			_, err := NewPromotionEngine(crashing, nil).Run(t.Context(), f.projectID)
			if !errors.Is(err, errPromotionCrash) {
				t.Fatalf("cleanup error = %v want crash", err)
			}
			beforeRetry, err := reg.GetPromotion(t.Context(), f.projectID)
			testutil.FailErr(t, "read recorded promotion", err)
			if beforeRetry.DraftIdentity == "" || beforeRetry.DraftMoved {
				t.Fatalf("promotion after identity write = %#v", beforeRetry)
			}
			if _, statErr := os.Lstat(promotedDraftRemovalPath(f.source)); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("removal tree should not exist before rename: %v", statErr)
			}
			if !tc.replace {
				f.restart(t)
				return
			}
			// Keep the original directory alive so its filesystem identity cannot be reused,
			// and place a byte-identical replacement at f.source.
			keptOriginal := filepath.Join(filepath.Dir(f.source), "kept-original-"+f.projectID)
			testutil.FailErr(t, "move original aside", os.Rename(f.source, keptOriginal))
			testutil.FailErr(t, "copy byte-identical replacement", workspace.CopyTreeExact(t.Context(), keptOriginal, f.source))
			replacementID, err := fspath.EntryIdentity(f.source)
			testutil.FailErr(t, "identify replacement", err)
			if fspath.SameEntryAcrossRestart(beforeRetry.DraftIdentity, replacementID) {
				t.Fatalf("replacement reused original identity %s", replacementID)
			}

			sqlDB, err := db.Open(f.dbPath)
			testutil.FailErr(t, "reopen store", err)
			t.Cleanup(func() { _ = sqlDB.Close() })
			reopened := NewSQLRegistry(sqlDB)
			_, err = NewPromotionEngine(reopened, nil).Run(t.Context(), f.projectID)
			var stepErr *PromotionStepError
			if !errors.As(err, &stepErr) || stepErr.Phase != PromotionCommitted || stepErr.Code != PromotionRecoveryRemovalConflict {
				t.Fatalf("step error = %#v want committed/removal_conflict", err)
			}
			afterRetry, err := reopened.GetPromotion(t.Context(), f.projectID)
			testutil.FailErr(t, "read promotion after conflict", err)
			if afterRetry.DraftIdentity != beforeRetry.DraftIdentity {
				t.Fatalf("draft identity overwritten: got %q want %q", afterRetry.DraftIdentity, beforeRetry.DraftIdentity)
			}
			if _, statErr := os.Lstat(filepath.Join(f.source, "idea.txt")); statErr != nil {
				t.Fatalf("byte-identical replacement was not preserved: %v", statErr)
			}
			if _, statErr := os.Lstat(promotedDraftRemovalPath(f.source)); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("replacement was moved to removal path: %v", statErr)
			}
		})
	}
}

func TestPromotionRefusesLateCollisionAtExclusiveRename(t *testing.T) {
	f, reg := newPromotionCrashFixture(t, nil)
	engine := NewPromotionEngine(reg, nil)
	advanceToCommitted(t, reg, engine, f.projectID)

	removal := promotedDraftRemovalPath(f.source)
	var lateIdentity string
	engine.beforeRename = func() error {
		// An empty directory at the removal path would be silently overwritten by
		// non-exclusive os.Rename, whereas RenameGuarded must refuse it.
		if err := os.MkdirAll(removal, 0o700); err != nil {
			return err
		}
		var err error
		lateIdentity, err = fspath.EntryIdentity(removal)
		return err
	}
	_, err := engine.Run(t.Context(), f.projectID)
	var stepErr *PromotionStepError
	if !errors.As(err, &stepErr) || stepErr.Phase != PromotionCommitted || stepErr.Code != PromotionRecoveryRemovalConflict {
		t.Fatalf("step error = %#v want committed/removal_conflict", err)
	}
	gotIdentity, idErr := fspath.EntryIdentity(removal)
	testutil.FailErr(t, "identify preserved late collision", idErr)
	if !fspath.SameEntryAcrossRestart(lateIdentity, gotIdentity) {
		t.Fatalf("late collision directory was overwritten: got %q want %q", gotIdentity, lateIdentity)
	}
	if _, statErr := os.Lstat(filepath.Join(f.source, "idea.txt")); statErr != nil {
		t.Fatalf("draft source was not preserved on late collision: %v", statErr)
	}
}

func TestPromotionRefusesCollisionAtRemovalPathBeforeRename(t *testing.T) {
	f, reg := newPromotionCrashFixture(t, nil)
	engine := NewPromotionEngine(reg, nil)
	advanceToCommitted(t, reg, engine, f.projectID)

	removal := promotedDraftRemovalPath(f.source)
	testutil.FailErr(t, "create foreign removal dir", os.MkdirAll(removal, 0o700))
	foreignFile := filepath.Join(removal, "foreign.txt")
	testutil.FailErr(t, "write foreign removal file", os.WriteFile(foreignFile, []byte("foreign-dir"), 0o600))

	_, err := engine.Run(t.Context(), f.projectID)
	var stepErr *PromotionStepError
	if !errors.As(err, &stepErr) || stepErr.Phase != PromotionCommitted || stepErr.Code != PromotionRecoveryRemovalConflict {
		t.Fatalf("step error = %#v want committed/removal_conflict", err)
	}
	got, readErr := os.ReadFile(foreignFile)
	testutil.FailErr(t, "read preserved collision", readErr)
	if string(got) != "foreign-dir" {
		t.Fatalf("collision content = %q want foreign-dir", got)
	}
	if _, statErr := os.Lstat(filepath.Join(f.source, "idea.txt")); statErr != nil {
		t.Fatalf("original draft was not preserved on collision: %v", statErr)
	}
	p, err := reg.Get(t.Context(), f.projectID)
	testutil.FailErr(t, "read stopped project", err)
	if wireProj := ToAPI(p); wireProj.Promotion == nil || wireProj.Promotion.Phase != string(PromotionCommitted) || wireProj.Promotion.RecoveryCode != string(PromotionRecoveryRemovalConflict) {
		t.Fatalf("wire promotion = %#v", wireProj.Promotion)
	}
}

func TestPromotionRefusesReplacedRemovalTreeOnRestart(t *testing.T) {
	f, reg := newPromotionCrashFixture(t, nil)
	engine := NewPromotionEngine(reg, nil)
	advanceToCommitted(t, reg, engine, f.projectID)

	engine.beforeRemoveEntry = func(string) error { return errPromotionCrash }
	_, err := engine.Run(t.Context(), f.projectID)
	if !errors.Is(err, errPromotionCrash) {
		t.Fatalf("cleanup error = %v want crash", err)
	}
	removal := promotedDraftRemovalPath(f.source)
	testutil.FailErr(t, "remove original removal tree", os.RemoveAll(removal))
	testutil.FailErr(t, "create replacement removal dir", os.MkdirAll(removal, 0o700))
	replacementFile := filepath.Join(removal, "replaced.txt")
	testutil.FailErr(t, "write replacement file", os.WriteFile(replacementFile, []byte("foreign-replacement"), 0o600))

	sqlDB, err := db.Open(f.dbPath)
	testutil.FailErr(t, "reopen store", err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	reopened := NewSQLRegistry(sqlDB)
	_, err = NewPromotionEngine(reopened, nil).Run(t.Context(), f.projectID)
	var stepErr *PromotionStepError
	if !errors.As(err, &stepErr) || stepErr.Phase != PromotionCommitted || stepErr.Code != PromotionRecoveryRemovalConflict {
		t.Fatalf("step error = %#v want committed/removal_conflict", err)
	}
	got, readErr := os.ReadFile(replacementFile)
	testutil.FailErr(t, "read preserved replacement", readErr)
	if string(got) != "foreign-replacement" {
		t.Fatalf("replacement content = %q want foreign-replacement", got)
	}
	p, err := reopened.Get(t.Context(), f.projectID)
	testutil.FailErr(t, "read stopped project", err)
	if wireProj := ToAPI(p); wireProj.Promotion == nil || wireProj.Promotion.Phase != string(PromotionCommitted) || wireProj.Promotion.RecoveryCode != string(PromotionRecoveryRemovalConflict) {
		t.Fatalf("wire promotion = %#v", wireProj.Promotion)
	}
}

func TestPromotionDraftChangedBeforeRenamePreservesSourceWithTypedCode(t *testing.T) {
	f, reg := newPromotionCrashFixture(t, nil)
	engine := NewPromotionEngine(reg, nil)
	advanceToCommitted(t, reg, engine, f.projectID)
	modified := filepath.Join(f.source, "idea.txt")
	testutil.FailErr(t, "modify draft before rename", os.WriteFile(modified, []byte("modified"), 0o600))

	_, err := engine.Run(t.Context(), f.projectID)
	var stepErr *PromotionStepError
	if !errors.As(err, &stepErr) || stepErr.Phase != PromotionCommitted || stepErr.Code != PromotionRecoveryDraftChanged {
		t.Fatalf("step error = %#v want committed/draft_changed", err)
	}
	got, readErr := os.ReadFile(modified)
	testutil.FailErr(t, "read preserved draft", readErr)
	if string(got) != "modified" {
		t.Fatalf("draft file = %q want modified", got)
	}
	if _, statErr := os.Lstat(promotedDraftRemovalPath(f.source)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("removal path created for changed draft: %v", statErr)
	}
	p, err := reg.Get(t.Context(), f.projectID)
	testutil.FailErr(t, "read stopped project", err)
	wireProj := ToAPI(p)
	if wireProj.Promotion == nil || wireProj.Promotion.Phase != string(PromotionCommitted) || wireProj.Promotion.RecoveryCode != string(PromotionRecoveryDraftChanged) || wireProj.Promotion.LastError == "" {
		t.Fatalf("wire promotion = %#v", wireProj.Promotion)
	}
}

func TestPromotionPreservesForeignFileBesideDraft(t *testing.T) {
	f, reg := newPromotionCrashFixture(t, nil)
	foreign := filepath.Join(filepath.Dir(f.source), "foreign.txt")
	testutil.FailErr(t, "write foreign file", os.WriteFile(foreign, []byte("untouched"), 0o600))
	_, err := NewPromotionEngine(reg, nil).Run(t.Context(), f.projectID)
	testutil.FailErr(t, "run promotion", err)
	got, err := os.ReadFile(foreign)
	testutil.FailErr(t, "read foreign file", err)
	if string(got) != "untouched" {
		t.Fatalf("foreign file = %q want untouched", got)
	}
}
