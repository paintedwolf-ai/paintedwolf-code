package worker

import (
	"errors"
	"github.com/lycaon/lycaon/internal/timelayout"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// resumeRun lets the workers of the paused run go, as going on does.
func resumeRun(t *testing.T, database db.Handle) error {
	t.Helper()
	_, err := database.ExecContext(t.Context(), `UPDATE workflow_runs SET status = 'running' WHERE id = 'run'`)
	return err
}

func pauseHold(status api.WorkerStatus) workerstate.HoldReason {
	if status == api.WorkerStatusHeld {
		return workerstate.HeldByPause
	}
	return ""
}

func TestWorkflowCancellationPreservesClaimsUntilRuntimeSettlement(t *testing.T) {
	for _, scope := range []string{"all", "running"} {
		t.Run(scope, func(t *testing.T) {
			database := testdbfixture.Open(t, "store.db")
			testdbseed.InsertWorkflowRun(t, database, "run", "parent", testdbseed.DefaultProjectID)
			q := NewSQLServices(database, 4).Queue
			q.SetWorkflowDomains(&WorkflowDomains{Runs: allowAllWorkflowRuns{}, Tasks: allowAllWorkflowRuns{}})
			ids := make([]string, 4)
			for i := range ids {
				status := api.WorkerStatusPending
				if i == 2 {
					status = api.WorkerStatusHeld
				}
				id, err := q.Enqueue(t.Context(), api.WorkerTask{
					Status: status, HoldReason: pauseHold(status),
					ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, WorkflowRunID: "run",
					AgentType: "implementer", Prompt: "fixture", Brief: "fixture",
				})
				testutil.FailErr(t, "enqueue workflow worker", err)
				ids[i] = id
			}
			running := claimCancellationWorker(t, q)
			waiting := claimCancellationWorker(t, q)
			_, err := q.Park(t.Context(), waiting)
			testutil.FailErr(t, "park workflow worker", err)
			queries := db.New(database)
			if scope == "all" {
				err = queries.RequestWorkflowWorkerCancellation(t.Context(), db.RequestWorkflowWorkerCancellationParams{
					WorkflowRunID: db.NullString("run"), RequestedAt: db.NullString(timelayout.Format(time.Now().UTC())),
				})
			} else {
				err = queries.RequestRunningWorkflowWorkerCancellation(t.Context(), db.RequestRunningWorkflowWorkerCancellationParams{
					WorkflowRunID: db.NullString("run"), RequestedAt: db.NullString(timelayout.Format(time.Now().UTC())),
				})
			}
			testutil.FailErr(t, "commit workflow stop intent", err)
			got, _ := q.reads.Get(running.ID)
			if got.Status != api.WorkerStatusRunning || got.ClaimToken != running.ClaimToken || got.Result != nil {
				t.Fatalf("workflow prematurely settled running claim: %+v", got)
			}
			won, err := q.Retry(t.Context(), running, errors.New("late provider response"))
			testutil.FailErr(t, "reject retry after workflow stop", err)
			if won {
				t.Fatal("workflow stop allowed retry")
			}
			testutil.FailErr(t, "resume held workflow workers", resumeRun(t, database))
			if scope == "running" {
				// A resumed worker is outside the earlier pause's cancellation set.
				claimCancellationWorker(t, q)
			}
			testutil.FailErr(t, "settle workflow cancellation", (&RunStopService{Queue: q, Tasks: q.reads}).SettleWorkerCancellationsByRunID(t.Context(), "run", "workflow stopped"))
			for i, id := range ids {
				got, _ := q.reads.Get(id)
				wantCanceled := scope == "all" || i < 2
				if (got.Status == api.WorkerStatusCanceled) != wantCanceled {
					t.Fatalf("worker %d scope=%s task=%+v", i, scope, got)
				}
			}
			var attemptStatus string
			testutil.FailErr(t, "inspect canceled attempt", database.QueryRowContext(t.Context(), "SELECT status FROM worker_attempts WHERE claim_token = ?", running.ClaimToken).Scan(&attemptStatus))
			if attemptStatus != "canceled" {
				t.Fatalf("workflow left attempt %q", attemptStatus)
			}
		})
	}
}
