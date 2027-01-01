package workerruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/branchretention"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/chats"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPublishedCopyAfterChatDeletion(t *testing.T) {
	for _, attachment := range []string{"attached", "detached"} {
		t.Run(attachment, func(t *testing.T) {
			f := newEngineFixture(t)
			ctx := t.Context()
			testdbseed.InsertSession(t, f.database, "parent", testdbseed.DefaultProjectID)
			q := f.engine.Queue
			_, err := q.Enqueue(ctx, api.WorkerTask{
				ProjectID:       testdbseed.DefaultProjectID,
				ParentSessionID: "parent",
				WorkspacePath:   f.project,
				WorkspaceRootID: "root-id",
				Scope:           &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}},
				AgentType:       "implementer",
				Prompt:          "Edit",
				Brief:           "Edit",
			})
			testutil.FailErr(t, "enqueue", err)
			task, err := q.ClaimNext(ctx, worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
			testutil.FailErr(t, "claim", err)
			task, err = q.Branches.ClaimWorkerBranch(ctx, task.ID)
			testutil.FailErr(t, "prepare", err)
			file := filepath.Join(task.WorkspaceRoot, "app.txt")
			testutil.FailErr(t, "edit", os.WriteFile(file, []byte("saved"), 0o644))
			won, err := q.Complete(ctx, task, api.WorkerResult{Status: "complete"})
			if !won || err != nil {
				t.Fatalf("complete: %v, %v", won, err)
			}
			journal, err := f.engine.Recovery.LoadWorkerJournal(task.ID)
			if err != nil || journal.LastPublishedCheckpointID == "" {
				t.Fatalf("missing publication: %+v, %v", journal, err)
			}
			service := chats.New(store.NewSQL(f.database).Sessions, &promptstate.MutexRegistry{}, nil, nil, chats.Lifecycle{})
			service.SetWorkers(f.engine.Cancel)
			testutil.FailErr(t, "delete chat", service.Delete(ctx, "parent"))
			engine := f.boot()
			branches := engine.Queue.Branches
			deps := branchretention.Deps{
				BranchRoot: engine.BranchRoot, Evict: branches.EvictBranch,
				Jobs: func(ctx context.Context) (map[string]branchretention.JobState, error) {
					rows, err := branches.ListBranchJobs(ctx)
					if err != nil {
						return nil, err
					}
					if len(rows) != 1 || rows[0].ID != task.ID || !rows[0].Sealed {
						t.Fatalf("worker after chat deletion: %+v", rows)
					}
					return map[string]branchretention.JobState{task.ID: {Sealed: rows[0].Sealed}}, nil
				},
			}
			before, err := branchretention.Inventory(ctx, deps.BranchRoot)
			testutil.FailErr(t, "inventory", err)
			if !before.Present || before.Bytes == 0 {
				t.Fatalf("missing copy in worker storage: %+v", before)
			}
			report, err := branchretention.ReclaimSealed(ctx, deps)
			if err != nil || report.Skipped != 1 || report.ReclaimedBytes != 0 || report.AllocatedBytes != before.Bytes {
				t.Fatalf("clear worker branches: %+v, %v", report, err)
			}
			registry := project.NewSQLRegistry(f.database)
			if err := registry.Delete(ctx, testdbseed.DefaultProjectID); !errors.Is(err, project.ErrProjectBusy) {
				t.Fatalf("removal with an undecided change: %v", err)
			}
			merge := worker.MergeService{Queue: engine.Tasks, Branches: branches, Store: engine.Promotions, Workspace: engine.Workspace, DataDir: f.dataRoot}
			_, err = merge.RejectOverlay(ctx, "", task.ID, "discard")
			testutil.FailErr(t, "reject worker changes", err)
			testutil.FailErr(t, "delete project", registry.Delete(ctx, testdbseed.DefaultProjectID))
			rows, err := branches.ListBranchJobs(ctx)
			if err != nil || len(rows) != 0 {
				t.Fatalf("worker after project deletion: %+v, %v", rows, err)
			}
			var roots []string
			if attachment == "attached" {
				roots = []string{f.project}
			}
			other, err := engine.Workspace.CreateWorkerWorkspace(ctx, t.TempDir(), "unpublished")
			testutil.FailErr(t, "prepare unused copy", err)
			testutil.FailErr(t, "record the folder no worker took", engine.Records.ReserveFolder(ctx, "unpublished"))
			for _, want := range []int{1, 0} {
				removed, err := engine.ReconcileWorkerSandboxes(ctx, roots)
				if err != nil || removed != want {
					t.Fatalf("removed %d, want %d after project deletion: %v", removed, want, err)
				}
			}
			if _, err := os.Stat(other.Root); !os.IsNotExist(err) {
				t.Fatalf("unpublished copy survived cleanup: %v", err)
			}
			after, err := branchretention.Inventory(ctx, deps.BranchRoot)
			if err != nil || after != before {
				t.Fatalf("worker storage: %+v, want %+v, %v", after, before, err)
			}
			if body, err := os.ReadFile(file); err != nil || string(body) != "saved" {
				t.Fatalf("retained worker file: %q, %v", body, err)
			}
		})
	}
}
