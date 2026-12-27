package worker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerstate"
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
	won, err := f.queue.store.CancelJob(t.Context(), "job-1", nil, keptChanges{})
	if err != nil || !won {
		t.Fatalf("cancel: won=%v err=%v", won, err)
	}
	if _, err := q.GetWorkerDecisionByJob(t.Context(), "job-1"); !db.IsNoRows(err) {
		t.Fatalf("question survived the stop: %v", err)
	}
}

func TestSQLQueueNotifyHeldByPause(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "held-by-pause.db")
	testdbseed.InsertSession(t, sqlDB, "sess-1", testdbseed.DefaultProjectID)
	testdbseed.InsertChildSession(t, sqlDB, "child-1", "sess-1")
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := sqlDB.ExecContext(ctx, `
		INSERT INTO worker_jobs (
			id, project_id, workspace_path, parent_session_id, child_session_id,
			agent_type, prompt, brief, execution_target, status, hold_reason,
			workflow_run_id, created_at
		) VALUES ('job-held', ?, '/tmp/ws', 'sess-1', 'child-1', 'implementer', 'p', 'b', 'local', ?, ?, 'run-paused', ?)`,
		testdbseed.DefaultProjectID, string(api.WorkerStatusHeld), string(workerstate.HeldByPause), now)
	testutil.FailErr(t, "insert held job", err)

	services := NewSQLServices(sqlDB, 2)
	q := services.Queue

	// Missing callback is a no-op.
	q.notifyHeldByPause(ctx, "job-held")

	var gotJob, gotRun string
	var gotCtxErr error
	var callbackErr error
	q.SetOnJobHeldByPause(func(cbCtx context.Context, jobID, runID string) error {
		gotJob, gotRun = jobID, runID
		gotCtxErr = cbCtx.Err()
		return callbackErr
	})

	// Canceled caller context still invokes callback under host context.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	q.notifyHeldByPause(canceledCtx, "job-held")
	if gotJob != "job-held" || gotRun != "run-paused" {
		t.Fatalf("callback got (%q, %q), want (job-held, run-paused)", gotJob, gotRun)
	}
	if gotCtxErr != nil {
		t.Fatalf("callback context err = %v, want nil", gotCtxErr)
	}

	// Callback error is logged and does not panic.
	callbackErr = errors.New("reconcile failed")
	q.notifyHeldByPause(ctx, "job-held")

	// Missing job does not invoke callback.
	gotJob, gotRun = "", ""
	q.notifyHeldByPause(ctx, "no-such-job")
	if gotJob != "" || gotRun != "" {
		t.Fatalf("missing job invoked callback with (%q, %q)", gotJob, gotRun)
	}

	// Unreadable store logs and does not invoke callback.
	testutil.FailErr(t, "close db", sqlDB.Close())
	q.notifyHeldByPause(ctx, "job-held")
	if gotJob != "" || gotRun != "" {
		t.Fatalf("closed db invoked callback with (%q, %q)", gotJob, gotRun)
	}
}
