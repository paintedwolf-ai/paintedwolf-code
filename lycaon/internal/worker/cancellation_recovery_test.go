package worker

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCancellationRecoveryContinuesPastCleanupFailure(t *testing.T) {

	q := cancellationQueue(t)
	q.maxRunning = 2
	for range 2 {
		id := enqueueCancellationWorker(t, q)
		claimCancellationWorker(t, q)
		_, err := q.RequestCancellation(t.Context(), id)
		testutil.FailErr(t, "request cancellation", err)
		expireCancellationClaim(t, q, id)
	}
	calls := 0
	cleanupErr := errors.New("first runtime has not exited")
	q.SetRunningCancel(func(context.Context, string) error {
		calls++
		if calls == 1 {
			return cleanupErr
		}
		return nil
	})
	recovered, err := q.RecoverExpiredClaims(t.Context())
	if !errors.Is(err, cleanupErr) || calls != 2 || len(recovered) != 1 || recovered[0].Status != api.WorkerStatusCanceled {
		t.Fatalf("recovery calls=%d outcomes=%+v err=%v", calls, recovered, err)
	}
	recovered, err = q.RecoverExpiredClaims(t.Context())
	testutil.FailErr(t, "retry incomplete cleanup", err)
	if len(recovered) != 1 || recovered[0].Status != api.WorkerStatusCanceled {
		t.Fatalf("remaining cancellation=%+v", recovered)
	}

}

type transientRecoveryQueue struct {
	WorkerQueue
	calls atomic.Int32
}

func (q *transientRecoveryQueue) RecoverExpiredClaims(ctx context.Context) ([]api.WorkerTask, error) {
	if q.calls.Add(1) == 1 {
		return nil, errors.New("transient recovery failure")
	}
	return q.WorkerQueue.RecoverExpiredClaims(ctx)
}

func TestPollerContinuesAfterInitialMaintenanceFailure(t *testing.T) {
	base := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent")
	id := enqueueCancellationWorker(t, base)
	queue := &transientRecoveryQueue{WorkerQueue: base}
	poller := NewLocalWorkerPoller(queue, base.reads, &countingStartExecutor{}, DefaultWorkersConfig(), discardOutcomeRecorder{})
	poller.MaintenanceInterval = time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- poller.Run(ctx) }()
	testutil.WaitFor(t, "the task completes after a second queue pass", func() bool {
		task, ok := base.reads.Get(id)
		return ok && task.Status == api.WorkerStatusComplete && queue.calls.Load() >= 2
	})
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("poller exit=%v", err)
	}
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
				id, err := q.Enqueue(t.Context(), api.WorkerTask{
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
			testutil.FailErr(t, "hold workflow worker", q.Hold(t.Context(), ids[2]))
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
			testutil.FailErr(t, "resume held workflow workers", queries.ReleaseWorkflowWorkers(t.Context(), db.NullString("run")))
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

// A job canceled for a batch abort leaves with its receipt or stays: a restart
// could not tell it from one that somebody canceled on its own.
func TestJobIsNotCanceledWithAnIncompleteAbortReceipt(t *testing.T) {
	f := newWorkerToolsFixture(t)
	f.claimRound(t, "job-1")
	receipts := func() (n int) {
		t.Helper()
		testutil.FailErr(t, "count receipts", f.db.QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM worker_operations WHERE kind = ?`, db.WorkerOperationBatchAbortJob).Scan(&n))
		return n
	}
	for name, abort := range map[string]workerrecords.JobAbort{
		"nothing":    {},
		"no batch":   {Actor: f.coord},
		"no session": {BatchID: "batch-1"},
	} {
		if won, err := f.queue.store.CancelJob(t.Context(), "job-1", nil, "", &abort); err == nil || won {
			t.Fatalf("%s: canceled=%v err=%v, want a refusal", name, won, err)
		}
		running, err := f.queue.store.List(t.Context(), testdbseed.DefaultProjectID, api.WorkerStatusRunning)
		testutil.FailErr(t, "list running jobs", err)
		if len(running) != 1 || running[0].ID != "job-1" || receipts() != 0 {
			t.Fatalf("%s: running = %+v with %d receipts, want job-1 with none", name, running, receipts())
		}
	}
	won, err := f.queue.store.CancelJob(t.Context(), "job-1", nil, "", &workerrecords.JobAbort{Actor: f.coord, BatchID: "batch-1"})
	if err != nil || !won || receipts() != 1 {
		t.Fatalf("complete receipt: canceled=%v err=%v receipts=%d, want one of each", won, err, receipts())
	}
}
