//go:build darwin || linux

package workerruntime

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestMountedWorkerPublicationBoundary(t *testing.T) {
	host := newRealEngineHost()
	host.requireAvailable(t)
	for _, end := range []string{"merged", "rejected", "stop"} {
		for _, edit := range []string{"published", "content", "commit", "staged", "reference"} {
			t.Run(end+"/"+edit, func(t *testing.T) {
				checkMountedPublication(t, host, end, edit)
			})
		}
	}
}

func checkMountedPublication(t *testing.T, host realEngineHost, end, edit string) {
	ctx := t.Context()
	admissiontest.Enable(t)
	f := newEngineFixture(t)
	t.Setenv("LYCAON_CONFIG_DIR", f.stateRoot)
	gittest.InitCommit(t, f.project, "source")
	coord, err := newWorkerRecovery(f.stateRoot, f.git)
	testutil.FailErr(t, "open recovery", err)
	f.engine.Recovery = coord
	selector := workspace.HostSelector()
	selector.BudgetFor = adaptertest.ZeroBudget
	f.bindWorkspace(selector)
	_, err = f.engine.Workspace.RecoverWorkerViews(ctx)
	testutil.FailErr(t, "recover", err)
	task := f.claimDefaultWorker()
	root := task.WorkspaceRoot
	state, found := workspace.BranchWorkspaceState(root)
	if !found || state.Adapter.PreparationKind != adapter.PreparationMounted {
		t.Fatalf("expected a mounted worker: %+v", state)
	}
	t.Cleanup(func() { host.detach(root) })
	file := filepath.Join(root, "app.txt")
	testutil.FailErr(t, "edit", os.WriteFile(file, []byte("published\n"), 0o644))
	gittest.CommitAll(t, root, "published")
	if end == "stop" {
		_, err := workspace.PublishBranchCheckpoint(ctx, f.stateRoot, root)
		testutil.FailErr(t, "seal before stopping", err)
	} else {
		won, err := f.engine.Queue.Complete(ctx, task, api.WorkerResult{Status: "complete"})
		if err != nil || !won {
			t.Fatalf("publish: won=%v err=%v", won, err)
		}
	}
	switch edit {
	case "content":
		testutil.FailErr(t, "later edit", os.WriteFile(file, []byte("late\n"), 0o644))
	case "commit":
		gittest.Run(t, root, "commit", "--allow-empty", "-m", "later")
	case "staged":
		gittest.Run(t, root, "rm", "--cached", "app.txt")
	case "reference":
		gittest.Run(t, root, "branch", "later")
	}
	if end == "stop" {
		testutil.FailErr(t, "cancel", f.engine.Queue.Cancel(ctx, task.ID, nil))
		current, ok, err := f.engine.Tasks.ReadTask(ctx, task.ID)
		if !ok || err != nil || current.Status != api.WorkerStatusCanceled || current.MergeStatus != api.WorkerMergeStatusPending || current.WorkspaceRoot != root {
			t.Fatalf("stopped result: %+v, %v", current, err)
		}
		return
	}
	_, err = f.database.ExecContext(ctx, "UPDATE worker_jobs SET merge_status = ? WHERE id = ?", end, task.ID)
	testutil.FailErr(t, "record disposition", err)
	releaseErr := f.engine.Promotions.ReleaseDisposedBranch(ctx, task.ID, f.engine.Workspace)
	current, ok, err := f.engine.Tasks.ReadTask(ctx, task.ID)
	if !ok || err != nil {
		t.Fatalf("read worker: %v", err)
	}
	_, statErr := os.Lstat(root)
	if edit == "published" {
		if releaseErr != nil || current.WorkspaceRoot != "" || !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("published folder remains: %q %v %v", current.WorkspaceRoot, releaseErr, statErr)
		}
	} else if releaseErr == nil || current.WorkspaceRoot != root || statErr != nil {
		t.Fatalf("lost later work: %q %v %v", current.WorkspaceRoot, releaseErr, statErr)
	}
}
