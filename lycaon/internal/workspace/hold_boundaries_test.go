package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/filelock"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
)

func branchLockFiles(root string) []string {
	return []string{root + branchUseLockSuffix, root + provisionLockSuffix}
}

// The lock files of a branch stay while anything is left at its place, and go with the hold of whoever
// removed the last of it.
func TestBranchLockFilesGoOnlyWithTheBranch(t *testing.T) {
	mgr := newMaterializedManager(t, t.TempDir(), platform.NewSelector(platform.Config{}), nil)
	binding, err := mgr.CreateWorkerWorkspace(t.Context(), materializedSource(t), "job-locks")
	testutil.FailErr(t, "create", err)
	hold, err := HoldBranch(binding.Root)
	testutil.FailErr(t, "hold", err)
	hold.Release()
	for _, path := range branchLockFiles(binding.Root) {
		_, err := os.Lstat(path)
		testutil.FailErr(t, "find a lock of a branch that stays", err)
	}
	testutil.FailErr(t, "destroy", mgr.DestroyWorkerWorkspace(t.Context(), binding))
	for _, path := range branchLockFiles(binding.Root) {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("a lock of a removed branch stays: %v", err)
		}
	}
}

// Whoever opened a lock file before a removal deleted it does not have the lock: another caller may have
// the file that is there now.
func TestALockOnADeletedFileIsNotTheBranchLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job"+provisionLockSuffix)
	var other *os.File
	locked, err := lockFileAt(path, func(file *os.File) (bool, error) {
		if other == nil {
			testutil.FailErr(t, "delete the lock file", os.Remove(path))
			var err error
			other, err = lockFileAt(path, filelock.TryExclusive)
			testutil.FailErr(t, "lock the new file", err)
		}
		return filelock.TryExclusive(file)
	})
	if !errors.Is(err, ErrBranchInUse) {
		t.Fatalf("two callers have the lock: %v, %v", locked, err)
	}
	testutil.FailErr(t, "close", other.Close())
}

// Between the check of a branch and its removal nobody else fills, evicts, reads or removes it.
func TestNothingComesBetweenTheCheckAndTheRemoval(t *testing.T) {
	const job = "job-held"
	type contender struct {
		run func(t *testing.T, mgr *Manager, source, root string) error
		// waits says that the contender goes on once the branch is gone; the others give up at once.
		waits bool
		after func(t *testing.T, source, root string)
	}
	gone := func(t *testing.T, _, root string) {
		if _, err := os.Lstat(root); !os.IsNotExist(err) {
			t.Fatalf("the branch is there again: %v", err)
		}
	}
	for name, c := range map[string]contender{
		"create it again": {waits: true, run: func(t *testing.T, mgr *Manager, source, _ string) error {
			_, err := mgr.CreateWorkerWorkspace(t.Context(), source, job)
			return err
		}, after: func(t *testing.T, _, root string) {
			raw, err := os.ReadFile(filepath.Join(root, "main.go"))
			testutil.FailErr(t, "read the new branch", err)
			if string(raw) != "package main\n" {
				t.Fatalf("the new branch has %q", raw)
			}
			_, err = LoadBranchLayout(root)
			testutil.FailErr(t, "read the new branch's record", err)
		}},
		"remove it too": {run: func(t *testing.T, mgr *Manager, _, root string) error {
			if err := mgr.DestroyWorkerWorkspace(t.Context(), &Binding{ID: job, Root: root}); !errors.Is(err, ErrBranchInUse) {
				return fmt.Errorf("remove a branch that is being removed: %w", err)
			}
			return nil
		}, after: gone},
		"evict it": {run: func(t *testing.T, mgr *Manager, _, root string) error {
			if err := mgr.EvictWorkerBranch(t.Context(), root); !errors.Is(err, ErrBranchInUse) {
				return fmt.Errorf("evict a branch that is being removed: %w", err)
			}
			return nil
		}, after: gone},
		"clean it up": {run: func(t *testing.T, mgr *Manager, source, _ string) error {
			removed, err := ReconcileStaleSandboxes(t.Context(), mgr.branchRoot, source, func(context.Context, *BranchHold) (RemovalConsent, error) {
				t.Error("the clean-up judged a branch that is being removed")
				return RemovalConsent{}, errNoRemovalConsent
			}, func(context.Context) (map[string]struct{}, error) { return map[string]struct{}{}, nil })
			if removed != 0 {
				t.Errorf("the clean-up removed %d branches", removed)
			}
			return err
		}, after: gone},
	} {
		t.Run(name, func(t *testing.T) {
			source := materializedSource(t)
			mgr := newMaterializedManager(t, t.TempDir(), platform.NewSelector(platform.Config{}), nil)
			binding, err := mgr.CreateWorkerWorkspace(t.Context(), source, job)
			testutil.FailErr(t, "create", err)
			testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(binding.Root, "main.go"), []byte("package edited\n"), 0o644))

			hold, err := HoldBranch(binding.Root)
			testutil.FailErr(t, "hold", err)
			consent, err := mgr.SettleForRemoval(t.Context(), hold, nil)
			testutil.FailErr(t, "check", err)
			started, done := make(chan struct{}), make(chan error, 1)
			go func() {
				close(started)
				done <- c.run(t, mgr, source, binding.Root)
			}()
			<-started
			if !c.waits {
				testutil.FailErr(t, name, <-done)
			}
			raw, err := os.ReadFile(filepath.Join(binding.Root, "main.go"))
			testutil.FailErr(t, "read the held branch", err)
			if string(raw) != "package edited\n" {
				t.Fatalf("the checked branch changed to %q", raw)
			}
			if c.waits {
				select {
				case err := <-done:
					t.Fatalf("went on while the branch was held: %v", err)
				default:
				}
			}
			testutil.FailErr(t, "remove", consent.removeBranch())
			testutil.FailErr(t, "forget", forgetRemovedBranch(t.Context(), mgr.stateRoot, hold))
			hold.Release()
			if c.waits {
				testutil.FailErr(t, name, <-done)
			}
			c.after(t, source, binding.Root)
			if _, err := consent.place(); !errors.Is(err, errNoRemovalConsent) {
				t.Fatalf("the consent outlives its hold: %v", err)
			}
			records, err := mgr.recovery.ListInterruptedRecords(job)
			testutil.FailErr(t, "list", err)
			if len(records) != 1 {
				t.Fatalf("records = %+v", records)
			}
		})
	}
}

// A removal whose caller gives up while the branch is judged removes nothing.
func TestARemovalGivenUpBeforeItsConsentRemovesNothing(t *testing.T) {
	source := materializedSource(t)
	mgr := newMaterializedManager(t, t.TempDir(), platform.NewSelector(platform.Config{}), nil)
	binding, err := mgr.CreateWorkerWorkspace(t.Context(), source, "job-given-up")
	testutil.FailErr(t, "create", err)
	ctx, giveUp := context.WithCancel(t.Context())
	defer giveUp()
	given := *binding
	given.Removal = func(context.Context) (RemovalGrounds, error) {
		giveUp()
		return RemovalGrounds{}, nil
	}
	if err := mgr.DestroyWorkerWorkspace(ctx, &given); !errors.Is(err, context.Canceled) {
		t.Fatalf("a given-up removal answered %v", err)
	}
	_, err = os.Lstat(filepath.Join(binding.Root, "main.go"))
	testutil.FailErr(t, "find the worker's file", err)
	_, err = LoadJobMeta(enginepaths.MetaDirForBranchRoot(binding.Root))
	testutil.FailErr(t, "read the branch's record", err)

	testutil.FailErr(t, "remove it later", mgr.DestroyWorkerWorkspace(t.Context(), binding))
	if _, err := os.Lstat(binding.Root); !os.IsNotExist(err) {
		t.Fatalf("the branch stays: %v", err)
	}
}

// A branch whose record cannot be read stays while it may have files or the read may work next time, and
// goes once neither can be.
func TestAnUnreadRecordKeepsABranchOnlyWhileItMayNameFiles(t *testing.T) {
	mkdir := func(t *testing.T, path string) { testutil.FailErr(t, "make "+path, os.MkdirAll(path, 0o755)) }
	broken := func(t *testing.T, record string) {
		testutil.FailErr(t, "break the record", os.WriteFile(record, []byte("not a record"), 0o600))
	}
	for name, c := range map[string]struct {
		arrange func(t *testing.T, mgr *Manager, root, record string)
		stays   bool
	}{
		"nothing left": {arrange: func(t *testing.T, _ *Manager, _, record string) { broken(t, record) }},
		"empty tree": {arrange: func(t *testing.T, _ *Manager, root, record string) {
			broken(t, record)
			mkdir(t, root)
		}},
		"tree with a file": {stays: true, arrange: func(t *testing.T, _ *Manager, root, record string) {
			broken(t, record)
			mkdir(t, root)
			testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(root, "notes.txt"), []byte("keep\n"), 0o600))
		}},
		"unreadable tree": {stays: true, arrange: func(t *testing.T, _ *Manager, root, record string) {
			broken(t, record)
			mkdir(t, root)
			testutil.FailErr(t, "close tree", os.Chmod(root, 0))
			t.Cleanup(func() { _ = os.Chmod(root, 0o700) })
		}},
		"the files of its view": {stays: true, arrange: func(t *testing.T, mgr *Manager, root, record string) {
			broken(t, record)
			project, job := branchIdentity(root)
			mkdir(t, filepath.Join(mgr.branchRoot, adapterRuntimeDirName, project, job))
		}},
		"a read that failed": {stays: true, arrange: func(t *testing.T, _ *Manager, _, record string) { mkdir(t, record) }},
	} {
		t.Run(name, func(t *testing.T) {
			mgr := newMaterializedManager(t, t.TempDir(), platform.NewSelector(platform.Config{}), nil)
			root := enginepaths.JobBranchDir(mgr.branchRoot, t.TempDir(), "job-unread")
			meta := enginepaths.MetaDirForBranchRoot(root)
			mkdir(t, meta)
			c.arrange(t, mgr, root, jobMetaPath(meta))
			err := mgr.DestroyWorkerWorkspace(t.Context(), &Binding{ID: "job-unread", Root: root})
			_, recordErr := os.Lstat(meta)
			if (err != nil) != c.stays || os.IsNotExist(recordErr) == c.stays {
				t.Fatalf("removal answered %v and the record %v, want it to stay: %t", err, recordErr, c.stays)
			}
		})
	}
}

func TestDestroyWorkerWorkspaceBoundaries(t *testing.T) {
	ctx := context.Background()
	stateRoot := t.TempDir()
	mgr := &Manager{stateRoot: stateRoot}

	// Negative: nil or empty binding is a safe no-op.
	testutil.FailErr(t, "destroy nil binding", mgr.DestroyWorkerWorkspace(ctx, nil))
	testutil.FailErr(t, "destroy empty binding", mgr.DestroyWorkerWorkspace(ctx, &Binding{}))

	// Positive: destroys engine-owned branch root, meta dir, and lock files while preserving siblings.
	branchesRoot := enginepaths.WorkerBranchesRootUnder(stateRoot)
	branchRoot := filepath.Join(branchesRoot, "proj-a", "job-1")
	metaDir := enginepaths.MetaDirForBranchRoot(branchRoot)
	siblingBranch := filepath.Join(branchesRoot, "proj-a", "job-2")
	for _, d := range []string{branchRoot, metaDir, siblingBranch} {
		testutil.FailErr(t, "mkdir "+d, os.MkdirAll(d, 0o755))
	}
	testutil.FailErr(t, "write lock", os.WriteFile(branchRoot+branchUseLockSuffix, []byte("l"), 0o644))

	testutil.FailErr(t, "DestroyWorkerWorkspace", mgr.DestroyWorkerWorkspace(ctx, &Binding{Root: branchRoot}))
	if _, err := os.Stat(branchRoot); !os.IsNotExist(err) {
		t.Fatalf("branchRoot still exists: %v", err)
	}
	if _, err := os.Stat(metaDir); !os.IsNotExist(err) {
		t.Fatalf("metaDir still exists: %v", err)
	}
	if _, err := os.Stat(siblingBranch); err != nil {
		t.Fatalf("DestroyWorkerWorkspace touched sibling branch: %v", err)
	}
}

func TestForgetRemovedBranchBoundaries(t *testing.T) {
	ctx := context.Background()
	forgetRemovedBranch := func(ctx context.Context, stateRoot, root string) error {
		hold, err := HoldBranch(root)
		if err != nil {
			return err
		}
		defer hold.Release()
		gaveUp, giveUp := context.WithCancel(ctx)
		giveUp()
		return forgetRemovedBranch(gaveUp, stateRoot, hold)
	}
	stateRoot := t.TempDir()

	// Negative: non-placed branchRoot (not under WorkerPlacementFolderOf) is a no-op and preserves state meta.
	nonPlaced := filepath.Join(stateRoot, "not-placed", "proj-a", "job-1")
	logical := filepath.Join(enginepaths.WorkerBranchesRootUnder(stateRoot), "proj-a", "job-1")
	logicalMeta := enginepaths.MetaDirForBranchRoot(logical)
	testutil.FailErr(t, "mkdir logicalMeta", os.MkdirAll(logicalMeta, 0o755))
	testutil.FailErr(t, "forget non-placed", forgetRemovedBranch(ctx, stateRoot, nonPlaced))
	if _, err := os.Stat(logicalMeta); err != nil {
		t.Fatalf("forgetRemovedBranch removed meta for non-placed path: %v", err)
	}

	// Negative: when logical tree exists in stateRoot, forgetRemovedBranch preserves logical meta.
	placedFolder := filepath.Join(t.TempDir(), enginepaths.WorkerPlacementDirName(os.Getuid(), stateRoot))
	placedBranch := filepath.Join(placedFolder, "proj-a", "job-1")
	testutil.FailErr(t, "mkdir logical tree", os.MkdirAll(logical, 0o755))
	testutil.FailErr(t, "mkdir placement folder", os.MkdirAll(placedFolder, 0o700))
	testutil.FailErr(t, "mark placement folder", os.WriteFile(filepath.Join(placedFolder, "placement.json"), []byte(`{"format_version":1}`), 0o600))
	testutil.FailErr(t, "forget with logical present", forgetRemovedBranch(ctx, stateRoot, placedBranch))
	if _, err := os.Stat(logicalMeta); err != nil {
		t.Fatalf("forgetRemovedBranch removed meta while logical tree exists: %v", err)
	}

	// Positive: when logical tree is absent, forgetRemovedBranch cleans up logical meta and locks.
	testutil.FailErr(t, "remove logical tree", os.RemoveAll(logical))
	testutil.FailErr(t, "write logical lock", os.WriteFile(logical+branchUseLockSuffix, []byte("l"), 0o644))
	testutil.FailErr(t, "forget with logical absent", forgetRemovedBranch(ctx, stateRoot, placedBranch))
	if _, err := os.Stat(logicalMeta); !os.IsNotExist(err) {
		t.Fatalf("logicalMeta not removed when logical absent: %v", err)
	}
	if _, err := os.Stat(logical + branchUseLockSuffix); !os.IsNotExist(err) {
		t.Fatalf("logical lock not removed when logical absent: %v", err)
	}
}

// Files placed in a multi-root branch outside its mapped project folders block eviction and go to
// recovery when the branch is removed.
func TestFilesBesideProjectFoldersAreKeptAndBlockEviction(t *testing.T) {
	primary, secondary := materializedSource(t), materializedSource(t)
	roots := []projectroot.RootRef{
		{ID: "p", Label: "primary", Path: primary, IsPrimary: true},
		{ID: "s", Label: "secondary", Path: secondary},
	}
	mgr := newMaterializedManager(t, t.TempDir(), platform.NewSelector(platform.Config{}), nil)
	binding, _, err := mgr.CreateWorkerBranch(t.Context(), roots, "p", "job-beside")
	testutil.FailErr(t, "create", err)
	_, err = PublishBranchCheckpoint(t.Context(), binding.Root)
	testutil.FailErr(t, "publish", err)

	notePath := filepath.Join(binding.Root, "notes.txt")
	nestedPath := filepath.Join(binding.Root, "extra", "sub.txt")
	testutil.FailErr(t, "write note", os.WriteFile(notePath, []byte("beside the roots\n"), 0o644))
	testutil.FailErr(t, "mkdir extra", os.MkdirAll(filepath.Dir(nestedPath), 0o755))
	testutil.FailErr(t, "write nested", os.WriteFile(nestedPath, []byte("nested beside\n"), 0o644))

	if err := mgr.EvictWorkerBranch(t.Context(), binding.Root); !errors.Is(err, ErrBranchRetained) {
		t.Fatalf("evicting a branch with unmapped files answered %v, want ErrBranchRetained", err)
	}
	if _, err := os.Lstat(notePath); err != nil {
		t.Fatalf("eviction removed unmapped note: %v", err)
	}

	testutil.FailErr(t, "destroy", mgr.DestroyWorkerWorkspace(t.Context(), binding))
	if _, err := os.Lstat(binding.Root); !os.IsNotExist(err) {
		t.Fatalf("destroyed branch still exists: %v", err)
	}
	records, err := mgr.recovery.ListInterruptedRecords("job-beside")
	testutil.FailErr(t, "list records", err)
	if len(records) != 1 {
		t.Fatalf("records = %+v, want 1", records)
	}
	for rel, want := range map[string]string{
		filepath.Join("tree", "notes.txt"):        "beside the roots\n",
		filepath.Join("tree", "extra", "sub.txt"): "nested beside\n",
	} {
		raw, err := os.ReadFile(filepath.Join(records[0].QuarantineDir, rel))
		testutil.FailErr(t, "read recovered "+rel, err)
		if string(raw) != want {
			t.Fatalf("%s = %q, want %q", rel, raw, want)
		}
	}
}

// One unreadable retention claim of another worker does not stop removal of unrelated branches:
// the removed branch's undecided result goes to recovery and removal finishes.
func TestUnreadableClaimOfAnotherWorkerStillRemovesAndPreservesBranch(t *testing.T) {
	source := materializedSource(t)
	mgr := newMaterializedManager(t, t.TempDir(), platform.NewSelector(platform.Config{}), nil)
	binding, err := mgr.CreateWorkerWorkspace(t.Context(), source, "job-clean")
	testutil.FailErr(t, "create", err)
	testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(binding.Root, "main.go"), []byte("package kept\n"), 0o644))
	_, err = PublishBranchCheckpoint(t.Context(), binding.Root)
	testutil.FailErr(t, "publish", err)

	corruptClaim := filepath.Join(mgr.recovery.RootDir(), "retention", "claim-broken.json")
	testutil.FailErr(t, "write corrupt claim", os.WriteFile(corruptClaim, []byte("{not json"), 0o600))

	testutil.FailErr(t, "destroy", mgr.DestroyWorkerWorkspace(t.Context(), binding))
	if _, err := os.Lstat(binding.Root); !os.IsNotExist(err) {
		t.Fatalf("branch stayed after destroy: %v", err)
	}
	records, err := mgr.recovery.ListInterruptedRecords("job-clean")
	testutil.FailErr(t, "list records", err)
	if len(records) != 1 {
		t.Fatalf("records = %+v, want 1", records)
	}
	raw, err := os.ReadFile(filepath.Join(records[0].QuarantineDir, "changed", "primary", "main.go"))
	testutil.FailErr(t, "read recovered main.go", err)
	if string(raw) != "package kept\n" {
		t.Fatalf("recovered main.go = %q", raw)
	}
}
