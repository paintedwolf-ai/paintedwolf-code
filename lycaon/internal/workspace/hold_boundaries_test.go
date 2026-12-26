package workspace

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRemoveBranchLocksBoundary(t *testing.T) {
	dir := t.TempDir()
	branchRoot := filepath.Join(dir, "job-1")
	testutil.FailErr(t, "mkdir branchRoot", os.MkdirAll(branchRoot, 0o755))
	useLock := branchRoot + branchUseLockSuffix
	provLock := branchRoot + provisionLockSuffix
	sibling := filepath.Join(dir, "keep-me.txt")
	for _, p := range []string{useLock, provLock, sibling} {
		testutil.FailErr(t, "write "+filepath.Base(p), os.WriteFile(p, []byte("x"), 0o644))
	}

	removeBranchLocks(branchRoot)

	if _, err := os.Stat(useLock); !os.IsNotExist(err) {
		t.Fatalf("use lock not removed: %v", err)
	}
	if _, err := os.Stat(provLock); !os.IsNotExist(err) {
		t.Fatalf("provision lock not removed: %v", err)
	}
	if _, err := os.Stat(sibling); err != nil {
		t.Fatalf("removeBranchLocks touched unrelated sibling: %v", err)
	}
	if _, err := os.Stat(branchRoot); err != nil {
		t.Fatalf("removeBranchLocks touched branchRoot: %v", err)
	}
}

func TestDestroyWorkerWorkspaceBoundaries(t *testing.T) {
	ctx := context.Background()
	stateRoot := t.TempDir()
	mgr := &Manager{stateRoot: stateRoot, branchRoot: enginepaths.WorkerBranchesRootUnder(stateRoot)}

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

func TestForgetPlacedBranchBoundaries(t *testing.T) {
	ctx := context.Background()
	stateRoot := t.TempDir()

	// Negative: non-placed branchRoot (not under WorkerPlacementFolderOf) is a no-op and preserves state meta.
	nonPlaced := filepath.Join(stateRoot, "not-placed", "proj-a", "job-1")
	logical := filepath.Join(enginepaths.WorkerBranchesRootUnder(stateRoot), "proj-a", "job-1")
	logicalMeta := enginepaths.MetaDirForBranchRoot(logical)
	testutil.FailErr(t, "mkdir logicalMeta", os.MkdirAll(logicalMeta, 0o755))
	testutil.FailErr(t, "forget non-placed", forgetPlacedBranch(ctx, stateRoot, nonPlaced))
	if _, err := os.Stat(logicalMeta); err != nil {
		t.Fatalf("forgetPlacedBranch removed meta for non-placed path: %v", err)
	}

	// Negative: when logical tree exists in stateRoot, forgetPlacedBranch preserves logical meta.
	placedFolder := filepath.Join(t.TempDir(), enginepaths.WorkerPlacementDirName(os.Getuid(), stateRoot))
	placedBranch := filepath.Join(placedFolder, "proj-a", "job-1")
	testutil.FailErr(t, "mkdir logical tree", os.MkdirAll(logical, 0o755))
	testutil.FailErr(t, "forget with logical present", forgetPlacedBranch(ctx, stateRoot, placedBranch))
	if _, err := os.Stat(logicalMeta); err != nil {
		t.Fatalf("forgetPlacedBranch removed meta while logical tree exists: %v", err)
	}

	// Positive: when logical tree is absent, forgetPlacedBranch cleans up logical meta and locks.
	testutil.FailErr(t, "remove logical tree", os.RemoveAll(logical))
	testutil.FailErr(t, "write logical lock", os.WriteFile(logical+branchUseLockSuffix, []byte("l"), 0o644))
	testutil.FailErr(t, "forget with logical absent", forgetPlacedBranch(ctx, stateRoot, placedBranch))
	if _, err := os.Stat(logicalMeta); !os.IsNotExist(err) {
		t.Fatalf("logicalMeta not removed when logical absent: %v", err)
	}
	if _, err := os.Stat(logical + branchUseLockSuffix); !os.IsNotExist(err) {
		t.Fatalf("logical lock not removed when logical absent: %v", err)
	}
}
