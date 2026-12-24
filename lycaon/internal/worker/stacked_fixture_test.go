package worker

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func (f *LayeredWorkerFixture) enqueueStacked(t *testing.T, baseID string) (string, error) {
	t.Helper()
	id, err := f.Queue.Enqueue(t.Context(), api.WorkerTask{ProjectID: testdbseed.DefaultProjectID, WorkspacePath: f.Source, WorkspaceRootID: "root-id",
		Scope:     &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"main.go", "child.go"}, BaseOverlayID: baseID},
		AgentType: "implementer", Prompt: "Extend main.go", Brief: "Extend main.go",
	})
	testutil.FailErr(t, "enqueue stacked", err)
	if _, err := f.Queue.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal}); err != nil {
		return id, err
	}
	return id, nil
}

func (f *LayeredWorkerFixture) CompleteWithChange(t *testing.T, task *api.WorkerTask, write func()) *api.WorkerTask {
	t.Helper()
	write()
	if won, err := f.Queue.Complete(t.Context(), task, api.WorkerResult{Status: "complete"}); err != nil || !won {
		t.Fatalf("Complete: won=%v err=%v", won, err)
	}
	completed, ok := f.Queue.reads.Get(task.ID)
	if !ok || completed.MergeStatus != api.WorkerMergeStatusPending {
		t.Fatalf("completed worker is not pending: %+v", completed)
	}
	return completed
}

func (f *LayeredWorkerFixture) ClaimChild(t *testing.T, baseID string) *api.WorkerTask {
	t.Helper()
	id, err := f.enqueueStacked(t, baseID)
	testutil.FailErr(t, "claim next stacked", err)
	child, err := f.Queue.Branches.ClaimWorkerBranch(t.Context(), id)
	testutil.FailErr(t, "claim stacked branch", err)
	next, ok := f.Queue.reads.Get(id)
	if !ok {
		t.Fatal("stacked job not found")
	}
	child.ClaimToken = next.ClaimToken
	return child
}
