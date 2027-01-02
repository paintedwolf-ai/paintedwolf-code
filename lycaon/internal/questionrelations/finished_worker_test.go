package questionrelations_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/questionrelations"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestFinishedJobsAreDoneAndSayHowTheyEnded drives every job status with every
// result it can declare through the store, and compares the task row with the
// job's finish events.
func TestFinishedJobsAreDoneAndSayHowTheyEnded(t *testing.T) {
	for _, status := range api.AllWorkerStatusValues() {
		for _, declared := range api.AllWorkerSummaryStatusValues() {
			t.Run(string(status)+"/"+string(declared), func(t *testing.T) {
				database := testdbfixture.Open(t, "states.db")
				testdbseed.InsertSession(t, database, "coord", testdbseed.DefaultProjectID)
				id, reachable := reachJobState(t, database, status, declared)
				task, outcomes := readTaskAndFinishes(t, database, id)

				if done := task.State == string(questionledgers.TaskDone); done != status.IsTerminal() {
					t.Fatalf("job %s reads as %+v", status, task)
				}
				if !status.IsTerminal() {
					if task.Outcome != nil || len(outcomes) != 0 {
						t.Fatalf("unfinished job reads as %+v with finishes %v", task, outcomes)
					}
					return
				}
				if task.Outcome == nil || task.SubState == nil || *task.SubState != string(declared) {
					t.Fatalf("finished job that declared %s reads as %+v", declared, task)
				}
				if reachable && (len(outcomes) != 1 || outcomes[0] != *task.Outcome) {
					t.Fatalf("task outcome %s, finish events %v", *task.Outcome, outcomes)
				}
			})
		}
	}
}

// reachJobState puts one job in status with a result declaring declared, by the
// store's own transition. A pair no transition produces is stored directly and
// reported unreachable: only its row can be read.
func reachJobState(t *testing.T, database *db.Store, status api.WorkerStatus, declared api.WorkerSummaryStatus) (string, bool) {
	t.Helper()
	services := worker.NewSQLServices(database, 1)
	id, err := services.Queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
		ParentSessionID: "coord", ProjectID: testdbseed.DefaultProjectID, AgentType: "implementer",
		Prompt: "work", Brief: "work", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue", err)
	claim := func() *api.WorkerTask {
		claimed, err := services.Queue.ClaimNext(t.Context(), worker.ClaimRequest{ClaimedBy: "fixture", ExecutionTarget: api.ExecutionTargetLocal})
		testutil.FailErr(t, "claim", err)
		if claimed == nil || claimed.ID != id {
			t.Fatalf("claimed %+v, want %s", claimed, id)
		}
		return claimed
	}
	result := api.WorkerResult{Status: string(declared)}
	committed := true
	switch {
	case status == api.WorkerStatusComplete && declared != api.WorkerSummaryStatusNeedsDecision:
		committed, err = services.Queue.Complete(t.Context(), claim(), result)
	case status == api.WorkerStatusFailed && declared == api.WorkerSummaryStatusFailed:
		committed, err = services.Queue.Fail(t.Context(), claim(), errors.New("failed"))
	case status == api.WorkerStatusCanceled:
		err = services.Queue.Cancel(t.Context(), id, &result)
	default:
		_, err = database.ExecContext(t.Context(),
			`UPDATE worker_jobs SET status = ?1, hold_reason = CASE WHEN ?1 = 'held' THEN 'decision' ELSE '' END,
			 result_json = json_object('status', ?2) WHERE id = ?3`, status, declared, id)
		testutil.FailErr(t, "store pair", err)
		return id, false
	}
	testutil.FailErr(t, "settle", err)
	if !committed {
		t.Fatal("settlement did not commit")
	}
	return id, true
}

func readTaskAndFinishes(t *testing.T, database *db.Store, id string) (recordrelations.TasksRow, []string) {
	t.Helper()
	tx, err := database.BeginReadTx(t.Context())
	testutil.FailErr(t, "begin read", err)
	defer func(tx *sql.Tx) { _ = tx.Rollback() }(tx)
	reader := questionrelations.ReaderContext{Tx: tx, Reach: recordrelations.Reach{
		Topology: recordrelations.Topology{SessionID: "coord"},
		Kinds:    map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true},
	}, Guards: questionrelations.GuardFacts{
		ResultCarriesOn: func(_ context.Context, _ *sql.Tx, _ []string) (map[string]bool, error) {
			return map[string]bool{id: false}, nil
		},
	}}
	tasks, _, err := questionrelations.ReadTasks(t.Context(), reader, recordrelations.Request{Equal: map[string]any{"id": id}})
	testutil.FailErr(t, "read task", err)
	if len(tasks) != 1 {
		t.Fatalf("tasks = %+v, want one", tasks)
	}
	events, _, err := questionrelations.ReadEvents(t.Context(), reader, recordrelations.Request{Equal: map[string]any{"kind": "worker_finished"}})
	testutil.FailErr(t, "read finishes", err)
	var outcomes []string
	for _, event := range events {
		if event.TaskId != nil && *event.TaskId == id && event.TaskOutcome != nil {
			outcomes = append(outcomes, *event.TaskOutcome)
		}
	}
	return tasks[0], outcomes
}
