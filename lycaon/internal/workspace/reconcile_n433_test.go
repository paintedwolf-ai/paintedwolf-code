//go:build darwin || linux

package workspace

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestStopAfterReleaseBeforeRebuildMarkerRecovers(t *testing.T) {
	ctx := t.Context()
	source := t.TempDir()
	writeTree(t, source, projectFiles)
	state := newPlacementFixture(t, Filesystem{}).state
	mgr := recoveryManagerAt(t, state)
	coord := mgr.recoveryCoordinator()

	// Create a branch, then simulate a mounted view whose release committed and
	// removed its mount identity, stopping right before markBranchNeedsRebuild ran.
	binding, err := mgr.CreateWorkerWorkspace(ctx, source, "worker-stopped-after-release")
	testutil.FailErr(t, "create branch", err)
	root := binding.Root
	t.Cleanup(func() {
		releaseBranchClaimState(root)
		sharedBranchViews.Delete(filepath.Clean(root))
	})

	metaDir := enginepaths.MetaDirForBranchRoot(root)
	meta, err := LoadJobMeta(metaDir)
	testutil.FailErr(t, "load meta", err)
	viewID := meta.ViewID
	if viewID == "" {
		viewID = binding.ID
		meta.ViewID = viewID
	}
	meta.AdapterID = adapter.AdapterFUSELinux
	meta.PreparationKind = adapter.PreparationMounted
	meta.SnapshotComplete = true
	meta.Settled = false
	testutil.FailErr(t, "write mounted meta", WriteJobMeta(metaDir, meta))

	// Record a committed release in the journal without a mount identity (as after ForgetReleasedView).
	testutil.FailErr(t, "record release begin", coord.RecordTransition(binding.ID, viewID, recovery.PhaseRelease, recovery.StateBegin, "", "release_view", nil, false))
	testutil.FailErr(t, "record release commit", coord.RecordTransition(binding.ID, viewID, recovery.PhaseRelease, recovery.StateCommitted, "", "release_view", nil, false))

	releaseBranchClaimState(root)
	sharedBranchViews.Delete(filepath.Clean(root))

	next := recoveryManagerAt(t, state)
	reports, err := next.RecoverWorkerViews(ctx)
	testutil.FailErr(t, "recover views", err)
	for _, r := range reports {
		if r.WorkerID == binding.ID && r.Disposition == recovery.RuntimeRefused {
			t.Fatalf("worker stopped after release was refused: %+v", r)
		}
	}
	after, err := LoadJobMeta(metaDir)
	testutil.FailErr(t, "load meta after recovery", err)
	if after.folderState() != folderSettled {
		t.Fatalf("folder state = %q, want %q", after.folderState(), folderSettled)
	}
}

func TestOpenPublicationPrefersCurrentStateRootOverStaleAbsolutePath(t *testing.T) {
	ctx := t.Context()
	source := t.TempDir()
	writeTree(t, source, projectFiles)
	state := newPlacementFixture(t, Filesystem{}).state
	mgr := recoveryManagerAt(t, state)

	binding, err := mgr.CreateWorkerWorkspace(ctx, source, "worker-open-pub")
	testutil.FailErr(t, "create branch", err)
	root := binding.Root
	t.Cleanup(func() {
		releaseBranchClaimState(root)
		sharedBranchViews.Delete(filepath.Clean(root))
	})
	testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(root, "main.go"), []byte("package edited\n"), 0o644))
	id, err := PublishBranchCheckpoint(ctx, state, root)
	testutil.FailErr(t, "publish", err)

	metaDir := enginepaths.MetaDirForBranchRoot(root)
	meta, err := LoadJobMeta(metaDir)
	testutil.FailErr(t, "load meta", err)

	// Point meta.CheckpointStoreDir to a stale copy that is damaged, while current state's store is intact.
	stale := t.TempDir()
	testutil.FailErr(t, "copy to stale", os.CopyFS(stale, os.DirFS(meta.CheckpointStoreDir)))
	setManifestState(t, stale, id, "damaged")
	meta.CheckpointStoreDir = stale

	store, manifest, err := meta.OpenPublication(state, id)
	if err != nil {
		t.Fatalf("OpenPublication with intact current state root failed because of stale CheckpointStoreDir: %v", err)
	}
	if store.RootDir() == stale {
		t.Fatalf("OpenPublication returned stale store %q instead of current state root store", store.RootDir())
	}
	if manifest.CheckpointID != id {
		t.Fatalf("manifest id = %q, want %q", manifest.CheckpointID, id)
	}
}
