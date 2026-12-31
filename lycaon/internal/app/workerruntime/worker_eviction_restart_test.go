package workerruntime

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestDispositionRestart(t *testing.T) {
	ctx := t.Context()
	f := newEngineFixture(t)
	f.faults = func(phase recovery.TransitionPhase, step string) error {
		if phase == recovery.PhaseRelease && step == "after_storage_withdrawal" {
			return errSimulatedCrash
		}
		return nil
	}
	f.boot()
	task := f.claimMountedWorker()
	root := task.WorkspaceRoot
	mutate(t, f.liveView(root), "saved\n")
	journalFromBranch(f, task)
	won, err := f.engine.Queue.Complete(ctx, task, api.WorkerResult{Status: "complete"})
	if !won || err != nil {
		t.Fatalf("complete worker: %v, %v", won, err)
	}
	_, err = f.database.ExecContext(ctx, "UPDATE worker_jobs SET merge_status = ? WHERE id = ?", api.WorkerMergeStatusRejected, task.ID)
	testutil.FailErr(t, "record disposition", err)
	err = f.engine.Promotions.ReleaseDisposedBranch(ctx, task.ID, f.engine.Workspace)
	if !errors.Is(err, errSimulatedCrash) {
		t.Fatalf("release did not reach withdrawal: %v", err)
	}
	f.faults = nil
	engine := f.boot()
	testutil.FailErr(t, "restart", engine.RecoverWorkerViews(ctx))
	_, err = engine.ReconcileWorkerSandboxes(ctx, []string{f.project})
	testutil.FailErr(t, "resume removal", err)
	for _, path := range []string{root, enginepaths.MetaDirForBranchRoot(root)} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("release left %s: %v", path, err)
		}
	}
}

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
	cp, err := workspace.PublishBranchCheckpoint(ctx, f.stateRoot, root)
	testutil.FailErr(t, "publish", err)
	if kind == "copy" {
		testbaseline.StageCopyEviction(t, f.engine.Workspace, root)
	} else {
		testutil.FailErr(t, "disconnect", f.engine.Workspace.SettleBranchRuntime(ctx, root, nil).Report())
	}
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
	ok, err := engine.Workspace.RebuildRecoveredBranch(ctx, root)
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
	err = engine.Workspace.DestroyWorkerWorkspace(ctx, &workspace.Binding{ID: task.ID, Root: root})
	if kind == "copy" {
		if !errors.Is(err, workspace.ErrBranchRetained) {
			t.Fatalf("release restored publication: %v", err)
		}
	} else {
		testutil.FailErr(t, "release", err)
	}
}
