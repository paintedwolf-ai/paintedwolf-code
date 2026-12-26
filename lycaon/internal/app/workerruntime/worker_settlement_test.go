package workerruntime

import (
	"errors"
	"os"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerFolderSettlement(t *testing.T) {
	for _, end := range []string{"complete", "stop"} {
		for _, edit := range []string{"clean", "changed"} {
			t.Run(end+"/"+edit, func(t *testing.T) {
				ctx := t.Context()
				f := newEngineFixture(t)
				task := f.claimMountedWorker()
				root := task.WorkspaceRoot
				if edit == "changed" {
					mutate(t, f.liveView(root), "worker change\n")
				}
				journalFromBranch(f, task)
				if end == "complete" {
					won, err := f.engine.Queue.Complete(ctx, task, api.WorkerResult{Status: "complete"})
					if err != nil || !won {
						t.Fatalf("complete worker: won=%v err=%v", won, err)
					}
				} else {
					testutil.FailErr(t, "stop worker", f.engine.Queue.Cancel(ctx, task.ID, nil))
				}
				got, ok, err := f.engine.Tasks.ReadTask(ctx, task.ID)
				if err != nil || !ok || !got.Status.IsTerminal() {
					t.Fatalf("worker settlement: %+v, %v", got, err)
				}
				if edit == "changed" {
					_, id, err := workspace.ReadBranchCheckpoint(root)
					if err != nil || id == "" || got.MergeStatus != api.WorkerMergeStatusPending || got.WorkspaceRoot != root {
						t.Fatalf("changed work: checkpoint=%q merge=%q folder=%q err=%v", id, got.MergeStatus, got.WorkspaceRoot, err)
					}
					return
				}
				for _, path := range []string{root, enginepaths.MetaDirForBranchRoot(root)} {
					if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("clean worker path %s remains: %v", path, err)
					}
				}
				if got.WorkspaceRoot != "" {
					t.Errorf("clean worker still owns %s", got.WorkspaceRoot)
				}
			})
		}
	}
}
