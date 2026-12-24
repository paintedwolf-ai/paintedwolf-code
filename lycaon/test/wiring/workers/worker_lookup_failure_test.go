package workers

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

type failFirstWorkspaceTaskRead struct {
	*worker.TaskReads
	job   string
	reads int
}

func (r *failFirstWorkspaceTaskRead) ReadTask(ctx context.Context, id string) (*api.WorkerTask, bool, error) {
	if id == r.job {
		r.reads++
		if r.reads == 1 {
			return nil, false, errors.New("fixture worker task lookup unavailable")
		}
	}
	return r.TaskReads.ReadTask(ctx, id)
}

func TestWorkerTaskLookupFailureStopsReadScopedTurn(t *testing.T) {
	f := newWorkerFlow(t, "worker-lookup-failure")
	agent := orchestration.ProfileRepoResearcher
	f.scripts.Push(agent, api.ToolCall{ID: "lookup-probe", Name: "command", Args: map[string]any{"command": "pwd"}})
	f.start("reader", agent, "Inspect the project.")
	q := f.h.Workers.Queue
	task, err := q.ClaimNext(f.ctx, worker.ClaimRequest{ProjectID: f.sess.ProjectID, ExecutionTarget: api.ExecutionTargetLocal, ClaimedBy: "lookup-failure-test"})
	testutil.FailErr(t, "claim read-scoped task", err)
	if task == nil || task.EffectiveScope().Mode != api.TaskScopeModeRead {
		t.Fatal("expected a claimed read-scoped task")
	}
	reader := &failFirstWorkspaceTaskRead{TaskReads: f.h.Workers.Tasks, job: task.ID}
	f.h.Sessions.Manager.Workers.Workspaces.SetTasks(reader)
	_, runErr := wiring.WiringWorkerExecutor(f.h).Execute(f.ctx, *task, worker.RunContextForTask(*task, f.dir))
	if runErr == nil || reader.reads != 1 {
		t.Fatalf("wanted a failed turn after one workspace task lookup, failed=%t reads=%d", runErr != nil, reader.reads)
	}
	won, err := q.Fail(f.ctx, task, runErr)
	testutil.FailErr(t, "settle failed worker", err)
	settled, ok := f.h.Workers.Tasks.Get(task.ID)
	if !won || !ok || settled == nil || settled.Status != api.WorkerStatusFailed || settled.Failure == nil || settled.Failure.Code != string(api.ApiErrorCodeWorkerWorkspaceUnavailable) {
		t.Fatal("settled task did not carry the workspace-unavailable failure")
	}
	if settled.ChildSessionID == "" {
		t.Fatal("worker did not enter its child session")
	}
	var receipts int
	err = f.h.DB.QueryRowContext(f.ctx, "SELECT COUNT(*) FROM invocation_receipts WHERE session_id = ?", settled.ChildSessionID).Scan(&receipts)
	testutil.FailErr(t, "count child tool calls", err)
	if receipts != 0 {
		t.Errorf("worker dispatched %d tool calls after the failed lookup", receipts)
	}
}
