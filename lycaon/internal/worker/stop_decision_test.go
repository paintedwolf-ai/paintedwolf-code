package worker

import (
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// Stopping a worker that is asking removes its unanswered question, so its
// next round does not suspend on it.
func TestStopRemovesTheWorkersQuestion(t *testing.T) {
	f := newWorkerToolsFixture(t)
	f.claimRound(t, "job-1")
	q := db.New(f.db)
	testutil.FailErr(t, "ask", q.UpsertWorkerDecision(t.Context(), db.UpsertWorkerDecisionParams{
		ChildSessionID: "child", JobID: "job-1", DecisionJson: `{"question":"which parser?"}`, CreatedAt: "2026-11-14T00:00:00Z",
	}))
	won, err := f.queue.store.CancelJob(t.Context(), "job-1", nil, "", nil)
	if err != nil || !won {
		t.Fatalf("cancel: won=%v err=%v", won, err)
	}
	if _, err := q.GetWorkerDecisionByJob(t.Context(), "job-1"); !db.IsNoRows(err) {
		t.Fatalf("question survived the stop: %v", err)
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
