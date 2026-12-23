package app

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestOneStatementReadsOneSnapshot commits a worker's completion and a user's
// answer between two relations of one SQL statement. The second relation must
// agree with the first, and the next statement must see both writes.
func TestOneStatementReadsOneSnapshot(t *testing.T) {
	store := openHostRecordsTestDB(t)
	testdbseed.InsertSessionWorkflowRun(t, store, "run-1", "coord-1", "running")
	setPendingFeedback(t, store, "coord-1", true)
	queue := worker.NewSQLServices(store, 1).Queue
	claimed := claimedWorker(t, queue)

	reach := recordrelations.Reach{
		Topology: recordrelations.Topology{SessionID: "coord-1"},
		Kinds:    map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true, recordrelations.SessionKind: true},
	}
	readers := questionReaders(store, reach)
	readTasks, writes := readers.Tasks, 0
	readers.Tasks = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.TasksRow, []recordrelations.Incomplete, error) {
		rows, gaps, err := readTasks(ctx, req)
		if writes++; writes == 1 {
			committed, completeErr := queue.Complete(t.Context(), claimed, api.WorkerResult{Status: "complete"})
			testutil.FailErr(t, "complete between relations", completeErr)
			if !committed {
				t.Error("completion between relations did not commit")
			}
			setPendingFeedback(t, store, "coord-1", false)
		}
		return rows, gaps, err
	}
	conn, err := shell.OpenReader(t.Context(), shell.Invocation{
		Args: []string{"records.db"}, Broker: &appRecordsTestBroker{readers: readers, reach: &reach}, Budget: appRecordsTestBudget{},
	})
	testutil.FailErr(t, "open records", err)
	t.Cleanup(func() { _ = conn.Close() })

	for _, want := range [][3]any{{"running", int64(0), "open"}, {"done", int64(1), "met"}} {
		cursor, err := conn.Execute(`SELECT t.state,
			(SELECT COUNT(*) FROM events e WHERE e.kind = 'worker_finished' AND e.task_id = t.id),
			(SELECT r.state FROM requirements r WHERE r.kind = 'user_input')
			FROM tasks t WHERE t.kind = 'worker'`, shell.Parameters{})
		testutil.FailErr(t, "read statement", err)
		row, err := cursor.Next()
		testutil.FailErr(t, "read row", err)
		testutil.FailErr(t, "close statement", cursor.Close())
		if len(row) != 3 || row[0] != want[0] || row[1] != want[1] || row[2] != want[2] {
			t.Fatalf("statement read (state, finishes, user input) = %v, want %v", row, want)
		}
	}
}

func claimedWorker(t *testing.T, queue *worker.SQLQueue) *api.WorkerTask {
	t.Helper()
	_, err := queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
		ParentSessionID: "coord-1", ProjectID: testdbseed.DefaultProjectID, AgentType: "implementer",
		Prompt: "work", Brief: "work", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue", err)
	claimed, err := queue.ClaimNext(t.Context(), worker.ClaimRequest{ClaimedBy: "fixture", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim", err)
	if claimed == nil {
		t.Fatal("no worker to claim")
	}
	return claimed
}
