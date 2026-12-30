package app

import (
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/recordrelations"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

// endRound takes a claimed round to status by the store's own transition.
func endRound(t *testing.T, jobs *worker.SQLStore, queue *worker.SQLQueue, claimed *api.WorkerTask, status api.WorkerStatus) error {
	t.Helper()
	ctx, ended := t.Context(), false
	var err error
	switch status {
	case api.WorkerStatusComplete:
		var done worker.JobCompletion
		done, err = jobs.CompleteJob(ctx, claimed.ID, api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete)}, claimed.ClaimToken, "", "", "", "")
		ended = done.Committed
	case api.WorkerStatusFailed:
		ended, err = queue.Fail(ctx, claimed, errors.New("boom"))
	case api.WorkerStatusCanceled:
		err = queue.FinishCanceled(ctx, claimed.ID, nil)
		ended = err == nil
	default:
		t.Fatalf("no transition ends a job as %s", status)
	}
	if err == nil && !ended {
		t.Fatalf("the round did not end as %s", status)
	}
	return err
}

// However a job ends, its question and its wait end in the same transaction.
// When that transaction is refused, all three stay as they were. A round that
// completes with an open question waits for the answer instead of ending, so
// there only the wait can be left.
func TestNothingOfAnEndedJobStaysOpen(t *testing.T) {
	for _, status := range api.WorkerStatusTerminalValues() {
		t.Run(string(status), func(t *testing.T) {
			ctx, store := t.Context(), openHostRecordsTestDB(t)
			jobs, queries := worker.NewSQLStore(store), db.New(store)
			startRound(t, store, api.WorkerTask{ID: "job"}, nil)
			claimed := claimRound(t, jobs)
			asks := status != api.WorkerStatusComplete
			if asks {
				_, err := sessiondecisions.NewSQL(store).Put(ctx, api.WorkerDecisionRequest{
					ChildSessionID: "child-job", WorkerID: "job", Question: "Which format?", Options: []string{"first", "second"},
					BlockerClass: api.WorkerBlockerDecision,
				})
				testutil.FailErr(t, "ask for a decision", err)
			}
			_, err := store.ExecContext(ctx, `INSERT INTO wait_leases
				(id, session_id, project_id, worker_job_id, tool_call_id, profile_id, status, until_complete, conditions_json, created_at, updated_at)
				VALUES ('wait', 'child-job', ?, 'job', 'call', 'profile', 'armed', 0, '[]', '2026-05-01T10:00:00Z', '2026-05-01T10:00:00Z')`,
				testdbseed.DefaultProjectID)
			testutil.FailErr(t, "arm a wait", err)

			assertOpen := func(want bool) {
				t.Helper()
				row, err := queries.GetWorkerJob(ctx, "job")
				testutil.FailErr(t, "read job", err)
				_, asked, err := sessiondecisions.NewSQL(store).GetByJob(ctx, "job")
				testutil.FailErr(t, "read decision", err)
				var armed bool
				testutil.FailErr(t, "read wait", store.QueryRowContext(ctx, `SELECT status = 'armed' FROM wait_leases WHERE id = 'wait'`).Scan(&armed))
				requirements, _, err := coordinatorReaders(store).Requirements(ctx, recordrelations.Request{Equal: map[string]any{"kind": "decision"}})
				testutil.FailErr(t, "read requirement", err)
				open := slices.ContainsFunc(requirements, func(r recordrelations.RequirementsRow) bool { return r.State == string(questionledgers.ReqOpen) })
				if ended := api.WorkerStatus(row.Status).IsTerminal(); ended == want || armed != want || asked != (want && asks) || open != (want && asks) {
					t.Fatalf("job ended = %v, decision kept = %v, wait armed = %v, requirement open = %v; want open = %v", ended, asked, armed, open, want)
				}
			}
			assertOpen(true)
			_, err = store.ExecContext(ctx, `CREATE TRIGGER refuse_events BEFORE INSERT ON event_log BEGIN SELECT RAISE(ABORT, 'refused'); END`)
			testutil.FailErr(t, "refuse events", err)
			if err := endRound(t, jobs, worker.NewSQLServices(store, 0).Queue, claimed, status); err == nil {
				t.Fatal("the round ended without its event")
			}
			assertOpen(true)
			_, err = store.ExecContext(ctx, `DROP TRIGGER refuse_events`)
			testutil.FailErr(t, "accept events", err)
			testutil.FailErr(t, "end the round", endRound(t, jobs, worker.NewSQLServices(store, 0).Queue, claimed, status))
			assertOpen(false)
		})
	}
}
