package workerruntime

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestEvictionRestart(t *testing.T) {
	for _, kind := range []string{"copy", "mount"} {
		stops := []string{"before_storage_move", "after_tree_clear"}
		if kind == "mount" {
			stops = append(stops, "after_storage_move", "after_storage_withdrawal")
		}
		for _, stop := range stops {
			for _, action := range []string{"cleanup", "open"} {
				t.Run(kind+"/"+stop+"/"+action, func(t *testing.T) {
					checkEvictionRestart(t, kind, stop, action)
				})
			}
		}
	}
}

func checkEvictionRestart(t *testing.T, kind, stop, action string) {
	ctx := t.Context()
	f := newEngineFixture(t)
	f.faults = func(phase recovery.TransitionPhase, step string) error {
		if phase == recovery.PhaseRelease && step == stop {
			return errSimulatedCrash
		}
		return nil
	}
	f.boot()
	var task *api.WorkerTask
	const content = "published work"
	if kind == "mount" {
		task = f.claimMountedWorker()
		mutate(t, f.liveView(task.WorkspaceRoot), content)
	} else {
		task = f.claimDefaultWorker()
		testutil.FailErr(t, "write", os.WriteFile(filepath.Join(task.WorkspaceRoot, "app.txt"), []byte(content), 0o644))
	}
	root := task.WorkspaceRoot
	cp, err := workspace.PublishBranchCheckpoint(ctx, root)
	testutil.FailErr(t, "publish", err)
	testutil.FailErr(t, "disconnect", f.engine.Workspace.SettleBranchRuntime(ctx, task.ID, root))
	meta := enginepaths.MetaDirForBranchRoot(root)
	removing := filepath.Join(meta, enginepaths.WorkerRemoving.Name())
	if err := f.engine.Workspace.EvictWorkerBranch(ctx, root, nil); !errors.Is(err, errSimulatedCrash) {
		t.Fatalf("eviction did not reach %s: %v", stop, err)
	}
	if stop == "before_storage_move" || stop == "after_storage_move" {
		_, err := os.Stat(filepath.Join(removing, "tree"))
		testutil.FailErr(t, "tree retained", err)
		if kind == "mount" {
			dir := meta
			if stop == "after_storage_move" {
				dir = removing
			}
			_, err = os.Stat(filepath.Join(dir, enginepaths.WorkerBacking.Name(), "working"))
			testutil.FailErr(t, "working files retained", err)
		}
	}
	f.faults = nil
	if kind == "mount" {
		f.selector = mountedSelector()
	}
	engine := f.boot()
	_, err = engine.Workspace.RecoverWorkerViews(ctx)
	testutil.FailErr(t, "settle startup", err)
	if action == "cleanup" {
		testutil.FailErr(t, "finish eviction", engine.Workspace.EvictWorkerBranch(ctx, root, nil))
		if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("eviction left tree: %v", err)
		}
	}
	_, err = engine.Recovery.VerifyCheckpointReconstructible(ctx, cp)
	testutil.FailErr(t, "checkpoint retained", err)
	ok, err := engine.Workspace.RebuildRecoveredBranch(ctx, root, task.ID)
	if !ok || err != nil {
		t.Fatalf("reopen: %v %v", ok, err)
	}
	if _, err := os.Lstat(removing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staging still present: %v", err)
	}
	var data []byte
	if kind == "mount" {
		data, err = f.liveView(root).Core.ReadFile(primaryPath)
	} else {
		data, err = os.ReadFile(filepath.Join(root, "app.txt"))
	}
	if err != nil || string(data) != content {
		t.Fatalf("reopened %q: %v", data, err)
	}
	testutil.FailErr(t, "release", engine.Workspace.DestroyWorkerWorkspace(ctx, &workspace.Binding{ID: task.ID, Root: root}))
}
