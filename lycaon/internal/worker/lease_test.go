package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestExpiredWorkerClaimRetriesAvailableAttempt(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	queue := NewSQLServices(sqlDB, 1).Queue
	queue.SetEventOutbox(eventoutbox.New(sqlDB, nil))
	testutil.FailErr(t, "insert", queue.store.InsertTask(t.Context(), api.WorkerTask{
		ID: "job-1", ProjectID: testdbseed.DefaultProjectID, AgentType: "implement",
		Prompt: "fixture", Brief: "fixture", ExecutionTarget: api.ExecutionTargetLocal, Status: api.WorkerStatusPending,
	}))
	claimed, err := queue.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "poller"})
	testutil.FailErr(t, "claim", err)
	if claimed.ClaimToken == "" || claimed.Attempt != 1 {
		t.Fatalf("claim = %+v", claimed)
	}
	testdbseed.InsertSession(t, sqlDB, "child-1", testdbseed.DefaultProjectID)
	testutil.FailErr(t, "bind child session", queue.SetChildSessionID(t.Context(), claimed.ID, "child-1"))
	branchRoot := filepath.Join(testbaseline.DataDir(t, sqlDB), "worker-branches", "worker-branch")
	bound, err := queue.store.SetWorkerWorkspace(t.Context(), claimed.ID, branchRoot, testbaseline.Durable(t, "root", sqlDB, claimed.ID, t.TempDir()))
	testutil.FailErr(t, "bind worker workspace", err)
	if !bound {
		t.Fatal("worker workspace was not bound")
	}
	ok, err := queue.RenewClaim(t.Context(), claimed.ID, "wrong-token")
	testutil.FailErr(t, "renew wrong token", err)
	if ok {
		t.Fatal("wrong token renewed claim")
	}
	_, err = sqlDB.ExecContext(t.Context(), `UPDATE worker_jobs SET lease_expires_at = ? WHERE id = ?`, timelayout.Format(time.Now().Add(-time.Minute)), claimed.ID)
	testutil.FailErr(t, "expire", err)
	recovered, err := queue.RecoverExpiredClaims(t.Context())
	testutil.FailErr(t, "recover", err)
	if len(recovered) != 0 {
		t.Fatalf("recovered = %+v", recovered)
	}
	retried, ok := queue.reads.Get(claimed.ID)
	if !ok || retried.Status != api.WorkerStatusPending || retried.ClaimToken != "" ||
		retried.ChildSessionID != "child-1" || retried.WorkspaceRoot != branchRoot {
		t.Fatalf("retried = %+v", retried)
	}
	var events int
	testutil.FailErr(t, "count outbox events", sqlDB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM event_outbox WHERE topic = 'worker' AND project_id = ?`, testdbseed.DefaultProjectID).Scan(&events))
	if events < 3 {
		t.Fatalf("worker outbox events = %d want at least 3", events)
	}
}

func TestExpiredWorkerClaimFailsAfterAttemptBudget(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	queue := NewSQLServices(sqlDB, 1).Queue
	queue.SetEventOutbox(eventoutbox.New(sqlDB, nil))
	testutil.FailErr(t, "insert", queue.store.InsertTask(t.Context(), api.WorkerTask{
		ID: "job-exhausted", ProjectID: testdbseed.DefaultProjectID, AgentType: "implement",
		Prompt: "fixture", Brief: "fixture", ExecutionTarget: api.ExecutionTargetLocal, Status: api.WorkerStatusPending,
	}))
	for attempt := 1; attempt <= maxWorkerExecutionAttempts; attempt++ {
		claimed, claimErr := queue.ClaimNext(t.Context(), ClaimRequest{
			ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "poller",
		})
		testutil.FailErr(t, "claim", claimErr)
		if claimed.Attempt != attempt {
			t.Fatalf("attempt = %d want %d", claimed.Attempt, attempt)
		}
		_, err := sqlDB.ExecContext(t.Context(), `UPDATE worker_jobs SET lease_expires_at = ? WHERE id = ?`, timelayout.Format(time.Now().Add(-time.Minute)), claimed.ID)
		testutil.FailErr(t, "expire", err)
		recovered, recoverErr := queue.RecoverExpiredClaims(t.Context())
		testutil.FailErr(t, "recover", recoverErr)
		if attempt < maxWorkerExecutionAttempts && len(recovered) != 0 {
			t.Fatalf("attempt %d recovered terminally = %+v", attempt, recovered)
		}
		if attempt == maxWorkerExecutionAttempts {
			if len(recovered) != 1 || recovered[0].Status != api.WorkerStatusFailed {
				t.Fatalf("exhausted recovery = %+v", recovered)
			}
		}
	}
	var attempts, results int
	testutil.FailErr(t, "count attempts", sqlDB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM worker_attempts WHERE worker_job_id = 'job-exhausted'`).Scan(&attempts))
	testutil.FailErr(t, "count results", sqlDB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM worker_results WHERE worker_job_id = 'job-exhausted'`).Scan(&results))
	if attempts != maxWorkerExecutionAttempts || results != 1 {
		t.Fatalf("attempts/results = %d/%d", attempts, results)
	}
}

// acceptReport stores the tool result that carries a host-accepted report.
func acceptReport(t *testing.T, q *SQLQueue, jobID, child string) {
	t.Helper()
	testdbseed.InsertSessionEntry(t, q.store.db, "report-entry", child, 1)
	result, err := json.Marshal(api.ToolResult{Tool: "complete_leg", Outcome: api.ToolResultOutcomeCompleted, WorkerReport: &api.WorkerReportAcceptance{
		WorkerID: jobID, Report: &api.WorkerCompletionReport{LegStatus: api.CompletionLegStatusComplete, Brief: "delivered"}, Grounding: &api.CitationGrounding{Traced: true},
	}})
	testutil.FailErr(t, "encode report", err)
	_, err = q.store.db.ExecContext(t.Context(), `INSERT INTO messages (id, entry_id, session_id, role, content, origin, authority, trust_tier, worker_job_id, tool_result_json, seq, ord, ts)
		VALUES ('report', 'report-entry', ?, 'tool', '', 'host', 'none', 'untrusted', ?, ?, 1, 1, ?)`, child, jobID, string(result), timelayout.Format(time.Now()))
	testutil.FailErr(t, "store report", err)
}

type scriptedExecutor struct {
	run func() (api.WorkerResult, error)
}

func (e scriptedExecutor) Execute(context.Context, api.WorkerTask, WorkerRunContext) (api.WorkerResult, error) {
	return e.run()
}
func (scriptedExecutor) AbortWorkerRuntime(context.Context, api.WorkerTask) error { return nil }

// However an attempt ends, and whichever it was, an accepted report leaves the
// job to be settled. Settling that keeps failing has the ordinary budget.
func TestAcceptedReportOutlivesTheAttemptThatDeliveredIt(t *testing.T) {
	endings := map[string]struct {
		run       func() (api.WorkerResult, error)
		complete  error
		permanent bool
	}{
		"host ended":    {},
		"turn failed":   {run: func() (api.WorkerResult, error) { return api.WorkerResult{}, errors.New("transient") }},
		"turn rejected": {run: func() (api.WorkerResult, error) { return api.WorkerResult{}, failure.ErrProviderNotConfigured }, permanent: true},
		"turn panicked": {run: func() (api.WorkerResult, error) { panic("boom") }, permanent: true},
		"commit failed": {run: func() (api.WorkerResult, error) { return api.WorkerResult{Status: "complete"}, nil }, complete: errors.New("transient")},
	}
	for name, ending := range endings {
		for last := 1; last <= maxWorkerExecutionAttempts; last++ {
			for _, reported := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/attempt %d/reported %v", name, last, reported), func(t *testing.T) {
					q := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent", "child")
					id := enqueueCancellationWorker(t, q)
					testutil.FailErr(t, "bind child", q.SetChildSessionID(t.Context(), id, "child"))
					task := claimCancellationWorker(t, q)
					for task.Attempt < last {
						_, err := q.Retry(t.Context(), task, errors.New("transient"))
						testutil.FailErr(t, "retry", err)
						task = claimCancellationWorker(t, q)
					}
					end := func(task *api.WorkerTask) {
						if ending.run == nil {
							expireCancellationClaim(t, q, id)
							_, err := q.RecoverExpiredClaims(t.Context())
							testutil.FailErr(t, "recover", err)
							return
						}
						var queue WorkerQueue = q
						if ending.complete != nil {
							queue = &failingCompleteQueue{SQLQueue: q, err: ending.complete}
						}
						poller := NewLocalWorkerPoller(queue, q.reads, scriptedExecutor{run: ending.run}, DefaultWorkersConfig(), discardOutcomeRecorder{})
						poller.terminalRetryMin = time.Millisecond
						poller.execute(t.Context(), task)
					}
					if reported {
						acceptReport(t, q, id, "child")
					}
					end(task)
					settling := 0
					for {
						job, _ := q.reads.Get(id)
						if job.Status != api.WorkerStatusPending {
							if job.Status != api.WorkerStatusFailed {
								t.Fatalf("job is %s", job.Status)
							}
							break
						}
						settling++
						end(claimCancellationWorker(t, q))
					}
					want := maxWorkerExecutionAttempts - last
					if ending.permanent {
						want = 0
					}
					if reported {
						want = maxWorkerExecutionAttempts
					}
					if settling != want {
						t.Fatalf("%d further attempts, want %d", settling, want)
					}
				})
			}
		}
	}
}

func TestLivePollerRescuesItsClaimBeforeExpirySweep(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	queue := NewSQLServices(sqlDB, 1).Queue
	queue.SetEventOutbox(eventoutbox.New(sqlDB, nil))
	testutil.FailErr(t, "insert", queue.store.InsertTask(t.Context(), api.WorkerTask{
		ID: "job-resume", ProjectID: testdbseed.DefaultProjectID, AgentType: "implement",
		Prompt: "fixture", Brief: "fixture", ExecutionTarget: api.ExecutionTargetLocal, Status: api.WorkerStatusPending,
	}))
	claimed, err := queue.ClaimNext(t.Context(), ClaimRequest{ClaimedBy: "poller"})
	testutil.FailErr(t, "claim", err)
	_, err = sqlDB.ExecContext(t.Context(), `UPDATE worker_jobs SET lease_expires_at = ? WHERE id = ?`, timelayout.Format(time.Now().Add(-time.Minute)), claimed.ID)
	testutil.FailErr(t, "expire", err)

	poller := NewLocalWorkerPoller(queue, queue.reads, nil, WorkersConfig{}, discardOutcomeRecorder{})
	_, execution := poller.registerExecution(t.Context(), claimed)
	defer poller.unregisterExecution(claimed.ID, execution)
	poller.renewActiveClaims(t.Context())
	recovered, err := queue.RecoverExpiredClaims(t.Context())
	testutil.FailErr(t, "recover after rescue", err)
	if len(recovered) != 0 {
		t.Fatalf("recovered live claim = %+v", recovered)
	}
}

func TestExpiredClaimRetryWakesClaimer(t *testing.T) {
	queue := newTestQueue(t, 1, testdbseed.DefaultProjectID)
	jobID, err := queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, Prompt: "fixture", Brief: "fixture",
		AgentType: "implement", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue", err)
	select {
	case <-queue.Wakes().Runnable:
	default:
	}
	claimed, err := queue.ClaimNext(t.Context(), ClaimRequest{ClaimedBy: "poller"})
	testutil.FailErr(t, "claim", err)
	past := time.Now().Add(-time.Minute)
	_, err = queue.store.db.ExecContext(t.Context(), "UPDATE worker_jobs SET lease_expires_at=? WHERE id=?", past.UTC().Format(time.RFC3339Nano), jobID)
	testutil.FailErr(t, "expire claim", err)

	recovered, err := queue.RecoverExpiredClaims(t.Context())
	testutil.FailErr(t, "recover", err)
	if len(recovered) != 0 {
		t.Fatalf("recovered = %+v", recovered)
	}
	retried, ok := queue.reads.Get(claimed.ID)
	if !ok || retried.Status != api.WorkerStatusPending || retried.Error != workerClaimExpiredError {
		t.Fatalf("retried = %+v", retried)
	}
	select {
	case <-queue.Wakes().Runnable:
	default:
		t.Fatal("retry did not wake the claimer")
	}
}

func TestProviderOutageDelaysWorkerClaimsAcrossRestart(t *testing.T) {
	ctx := t.Context()
	db := testdbfixture.Open(t, "queue.db")
	testdbseed.InsertSession(t, db, "parent", testdbseed.DefaultProjectID)
	now := time.Now()
	open := func() *SQLQueue {
		q := NewSQLServices(db, 8).Queue
		q.store.now = func() time.Time { return now }
		return q
	}
	q := open()
	enqueue := func() string {
		id, err := q.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, AgentType: "implementer", Prompt: "fixture", Brief: "fixture", ExecutionTarget: api.ExecutionTargetLocal})
		testutil.FailErr(t, "enqueue", err)
		return id
	}
	claim := func() *api.WorkerTask {
		task, err := q.ClaimNext(ctx, ClaimRequest{ClaimedBy: "local", ExecutionTarget: api.ExecutionTargetLocal})
		testutil.FailErr(t, "claim", err)
		return task
	}
	none := func() {
		t.Helper()
		if _, err := q.ClaimNext(ctx, ClaimRequest{ClaimedBy: "local"}); !errors.Is(err, ErrNoPendingJobs) {
			t.Fatalf("unexpected claim during outage: %v", err)
		}
	}
	var sends atomic.Int32
	var status atomic.Int32
	status.Store(http.StatusBadGateway)
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sends.Add(1)
		w.WriteHeader(int(status.Load()))
		fmt.Fprint(w, "<html>raw gateway diagnostics</html>")
	}))
	defer gateway.Close()
	request := func(task *api.WorkerTask) {
		resp, err := gateway.Client().Get(gateway.URL)
		testutil.FailErr(t, "request", err)
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			won, err := q.Complete(ctx, task, api.WorkerResult{Status: "complete", Summary: "done"})
			testutil.FailErr(t, "complete", err)
			if !won {
				t.Fatal("lost completion")
			}
			return
		}
		e := providerretry.ExhaustedHTTPError("route-a", "model", resp.StatusCode, 1, errors.New("<html>raw gateway diagnostics</html>"))
		won, err := q.Retry(ctx, task, e)
		testutil.FailErr(t, "retry", err)
		if !won {
			t.Fatal("lost retry transition")
		}
		got, _ := q.reads.Get(task.ID)
		if got.Failure == nil || got.Failure.UpstreamStatus != 502 || strings.Contains(got.Error, "<html>") {
			t.Fatalf("unsafe or missing failure: %+v", got)
		}
	}
	ids := make([]string, 4)
	for i := range ids {
		ids[i] = enqueue()
	}
	for range ids {
		request(claim())
	}
	q = open()
	now = now.Add(8 * time.Second)
	none()
	if sends.Load() != 4 {
		t.Fatalf("short outage sent %d", sends.Load())
	}
	for _, id := range ids {
		job, _ := q.reads.Get(id)
		if job.Attempt != 1 {
			t.Fatalf("budget spent: %+v", job)
		}
	}
	// A new healthy route can run while every delayed retry is waiting.
	healthy := enqueue()
	other := claim()
	if other.ID != healthy {
		t.Fatal("unrelated route blocked")
	}
	won, err := q.Complete(ctx, other, api.WorkerResult{Status: "complete", Summary: "healthy"})
	testutil.FailErr(t, "healthy", err)
	if !won {
		t.Fatal("healthy claim lost")
	}
	now = now.Add(5 * time.Second)
	probe := claim()
	none()
	request(probe)
	none()
	// One failed probe moves the remaining sibling deadlines together.
	if sends.Load() != 5 {
		t.Fatalf("burst of recovery probes: %d", sends.Load())
	}
	canceled := ""
	for _, id := range ids {
		if id != probe.ID {
			canceled = id
			break
		}
	}
	testutil.FailErr(t, "cancel delayed job", q.Cancel(ctx, canceled, nil))
	now = now.Add(25 * time.Second)
	status.Store(http.StatusOK)
	for range 3 {
		a := claim()
		none()
		request(a)
	}
	none()
	if sends.Load() != 8 {
		t.Fatalf("wrong physical send count: %d", sends.Load())
	}
}

func TestOutagePacingPreservesOtherUpstreamPolicies(t *testing.T) {
	for _, status := range []int{400, 429, 503} {
		err := providerretry.ExhaustedHTTPError("route", "model", status, 1, errors.New("<html>private gateway</html>"))
		msg, f, outage := executionFailure(nil, err)
		if f.UpstreamStatus != status || outage || strings.Contains(msg, "<html>") {
			t.Fatalf("status %d: %s %+v", status, msg, f)
		}
		if status == 400 && executionErrorRetryable(err) {
			t.Fatal("permanent error treated as retryable")
		}
	}
}

func TestCancellationRecoveryContinuesPastCleanupFailure(t *testing.T) {

	q := cancellationQueue(t)
	q.maxRunning = 2
	for range 2 {
		id := enqueueCancellationWorker(t, q)
		claimCancellationWorker(t, q)
		_, err := q.RequestCancellation(t.Context(), id, workerrecords.NewStop(workerrecords.StopByPerson, ""))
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

func TestUnreadableReportCannotExposeOlderAcceptance(t *testing.T) {
	ctx := t.Context()
	q := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent", "child")
	id := enqueueCancellationWorker(t, q)
	testutil.FailErr(t, "bind child", q.SetChildSessionID(ctx, id, "child"))
	acceptReport(t, q, id, "child")
	testdbseed.InsertSessionEntry(t, q.store.db, "later-entry", "child", 2)
	_, err := q.store.db.ExecContext(ctx, `INSERT INTO messages (id, entry_id, session_id, role, content, origin, authority, trust_tier, worker_job_id, tool_result_json, seq, ord, ts)
		SELECT 'later', 'later-entry', session_id, role, content, origin, authority, trust_tier, worker_job_id, '[]', 2, 2, ts FROM messages WHERE id='report'`)
	testutil.FailErr(t, "insert damaged later result", err)
	queries := db.New(q.store.db)
	if result, _, err := latestAcceptedReport(ctx, queries, id); !db.IsDamaged(err) || result != nil {
		t.Fatalf("latest accepted report = %+v, %v", result, err)
	}
	for _, raw := range []string{
		`{"tool":"complete_leg","outcome":42,"worker_report":{}}`,
		`{"tool":42,"outcome":"completed","worker_report":{}}`,
		`{"tool":"complete_leg","worker_report":{}}`,
	} {
		_, err = q.store.db.ExecContext(ctx, `UPDATE messages SET tool_result_json=? WHERE id='later'`, raw)
		testutil.FailErr(t, "damage report discriminator", err)
		if _, accepted, err := q.reads.AttemptsSpent(ctx, id); !db.IsDamaged(err) || accepted {
			t.Errorf("attempts after %s: accepted=%v err=%v", raw, accepted, err)
		}
	}
	_, err = q.store.db.ExecContext(ctx, `UPDATE messages SET tool_result_json='{"tool":"read","outcome":"completed"}' WHERE id='later'`)
	testutil.FailErr(t, "restore unrelated tool result", err)
	result, _, err := latestAcceptedReport(ctx, queries, id)
	testutil.FailErr(t, "read accepted report", err)
	if result == nil || result.WorkerID != id {
		t.Fatalf("recovered acceptance = %+v", result)
	}
}

// A tool call that returned nothing is stored without a structured result. It bears no report, so
// it neither damages the job nor hides the report accepted before it.
func TestAMessageWithoutAReportLeavesTheAcceptedOne(t *testing.T) {
	ctx := t.Context()
	empty, err := db.MarshalJSON((*api.ToolResult)(nil))
	testutil.FailErr(t, "encode an absent result", err)
	for name, stored := range map[string]any{
		"no_result": empty, "blank": "", "null": "null", "null_report": `{"tool":"read","outcome":"completed","worker_report":null}`,
	} {
		for _, reported := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/reported=%v", name, reported), func(t *testing.T) {
				q := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent", "child")
				id := enqueueCancellationWorker(t, q)
				testutil.FailErr(t, "bind child", q.SetChildSessionID(ctx, id, "child"))
				acceptReport(t, q, id, "child")
				testdbseed.InsertSessionEntry(t, q.store.db, "later-entry", "child", 2)
				_, err := q.store.db.ExecContext(ctx, `INSERT INTO messages (id, entry_id, session_id, role, content, origin, authority, trust_tier, worker_job_id, tool_result_json, seq, ord, ts)
					SELECT 'later', 'later-entry', session_id, role, '', origin, authority, trust_tier, worker_job_id, ?, 2, 2, ts FROM messages WHERE id='report'`, stored)
				testutil.FailErr(t, "insert later message", err)
				if !reported {
					_, err = q.store.db.ExecContext(ctx, `UPDATE messages SET tool_result_json=? WHERE id='report'`, stored)
					testutil.FailErr(t, "replace the report", err)
				}
				if _, accepted, err := q.reads.AttemptsSpent(ctx, id); err != nil || accepted != reported {
					t.Fatalf("accepted=%v err=%v", accepted, err)
				}
			})
		}
	}
}
