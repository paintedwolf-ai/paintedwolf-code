//go:build darwin || linux

package workspace

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testvolume"
)

func TestCheckpointRecoveryUsesTheCurrentStore(t *testing.T) {
	for _, placement := range []string{"local", "placed"} {
		t.Run(placement, func(t *testing.T) {
			project := t.TempDir()
			if placement == "placed" {
				volume, ran := testvolume.Shared(t, testvolume.Movable)
				if ran {
					return
				}
				project = volume.Dir(t, "project")
			}
			writeTree(t, project, projectFiles)
			states := []string{"whole", "absent", "unreadable", "damaged"}
			for _, recorded := range states {
				for _, current := range states {
					t.Run(recorded+"/"+current, func(t *testing.T) {
						checkRecoveredStore(t, project, placement == "placed", recorded, current)
					})
				}
			}
		})
	}
}

func recoveryManagerAt(t *testing.T, state string) *Manager {
	t.Helper()
	branches := enginepaths.WorkerBranchesRootUnder(state)
	base := enginepaths.WorkerRecoveryRootUnder(state)
	store, err := checkpoint.NewStore(filepath.Join(base, "checkpoints"))
	testutil.FailErr(t, "open checkpoints", err)
	git, err := OpenPrivateGit(branches)
	testutil.FailErr(t, "open private git", err)
	coord, err := recovery.NewCoordinator(recovery.CoordinatorConfig{
		RootDir: filepath.Join(base, "state"), CheckpointStore: store,
		GitStore: git.Store(), GitManager: git, ProcessCtrl: recovery.RecordedProcessController{},
	})
	testutil.FailErr(t, "open recovery", err)
	return NewManager(branches, platform.NewSelector(platform.Config{}), Filesystem{CloneFile: testvolume.CopyAsClone}).WithRecovery(coord).WithPrivateGit(git)
}

func checkRecoveredStore(t *testing.T, project string, placed bool, recorded, current string) {
	t.Helper()
	state := newPlacementFixture(t, Filesystem{}).state
	first := recoveryManagerAt(t, state)
	binding, err := first.CreateWorkerWorkspace(t.Context(), project, "worker")
	testutil.FailErr(t, "create branch", err)
	if (binding.Preparation.PlacementFolder != "") != placed {
		t.Fatalf("unexpected placement %+v", binding.Preparation)
	}
	root := binding.Root
	t.Cleanup(func() {
		releaseBranchClaimState(root)
		sharedBranchViews.Delete(filepath.Clean(root))
	})
	metaDir := enginepaths.MetaDirForBranchRoot(root)
	testutil.FailErr(t, "worker edit", os.WriteFile(filepath.Join(root, "main.go"), []byte("package edited\n"), 0o644))
	id, err := PublishBranchCheckpoint(t.Context(), state, root)
	testutil.FailErr(t, "publish", err)
	meta, err := LoadJobMeta(metaDir)
	testutil.FailErr(t, "load publication", err)
	if id == "" || meta.LastPublishedCheckpointID != id {
		t.Fatalf("publication %q, recorded %q", id, meta.LastPublishedCheckpointID)
	}
	currentStore, previous := meta.CheckpointStoreDir, t.TempDir()
	testutil.FailErr(t, "copy previous store", os.CopyFS(previous, os.DirFS(currentStore)))
	meta.CheckpointStoreDir = previous
	testutil.FailErr(t, "restore address", WriteJobMeta(metaDir, meta))
	setManifestState(t, previous, id, recorded)
	setManifestState(t, currentStore, id, current)
	want := previous
	if recorded == "absent" && (current == "whole" || current == "absent") {
		want = currentStore
	}
	unavailable := recorded == "damaged" || recorded == "unreadable" ||
		recorded == "absent" && (current == "damaged" || current == "unreadable")
	for restart := range 2 {
		releaseBranchClaimState(root)
		sharedBranchViews.Delete(filepath.Clean(root))
		next := recoveryManagerAt(t, state)
		_, err = next.RecoverWorkerViews(t.Context())
		testutil.FailErr(t, "recover", err)
		got, err := LoadJobMeta(metaDir)
		testutil.FailErr(t, "reopen address", err)
		if got.CheckpointStoreDir != want || got.LastPublishedCheckpointID != id {
			t.Fatalf("restart %d recorded (%q, %q), want (%q, %q)", restart, got.CheckpointStoreDir, got.LastPublishedCheckpointID, want, id)
		}
		err = next.republishLostCheckpoint(t.Context(), root)
		if (err != nil) != unavailable {
			t.Fatalf("restart %d recovery error %v, want unavailable=%t", restart, err, unavailable)
		}
		if !unavailable {
			store, err := checkpoint.NewStore(want)
			testutil.FailErr(t, "open selected store", err)
			_, err = store.LoadManifest(id)
			testutil.FailErr(t, "read selected result", err)
		}
	}
}

func setManifestState(t *testing.T, store, id, state string) {
	t.Helper()
	file := filepath.Join(store, "checkpoints", id, "manifest.json")
	switch state {
	case "whole":
	case "absent":
		testutil.FailErr(t, "remove manifest", os.Remove(file))
	case "unreadable":
		testutil.FailErr(t, "remove manifest", os.Remove(file))
		testutil.FailErr(t, "unreadable manifest", os.Symlink("manifest.json", file))
	case "damaged":
		testutil.FailErr(t, "remove published manifest", os.Remove(file))
		testutil.FailErr(t, "damage manifest", os.WriteFile(file, []byte("{"), 0o600))
	default:
		t.Fatal(state)
	}
}
