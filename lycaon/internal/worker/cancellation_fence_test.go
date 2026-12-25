package worker

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func cancellationQueue(t *testing.T) *SQLQueue {
	t.Helper()

	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	return NewSQLServices(database, 1).Queue
}

func enqueueCancellationWorker(t *testing.T, q WorkerQueue) string {
	return enqueueCancellationWorkerIn(t, q, api.WorkerStatusPending)
}

func enqueueCancellationWorkerIn(t *testing.T, q WorkerQueue, status api.WorkerStatus) string {
	t.Helper()
	id, err := q.Enqueue(t.Context(), api.WorkerTask{Status: status, ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, AgentType: "implementer", Prompt: "fixture", Brief: "fixture", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "enqueue cancellation worker", err)
	return id
}

func claimCancellationWorker(t *testing.T, q WorkerQueue) *api.WorkerTask {
	t.Helper()
	task, err := q.ClaimNext(t.Context(), ClaimRequest{ClaimedBy: "fixture"})
	testutil.FailErr(t, "claim cancellation worker", err)
	return task
}

func TestCancellationFencesOutcomesBeforeRuntimeJoin(t *testing.T) {

	q := cancellationQueue(t)
	id := enqueueCancellationWorker(t, q)
	task := claimCancellationWorker(t, q)
	callback := func(ctx context.Context, jobID string) error {
		got, _ := q.reads.Get(jobID)
		if got.Status != api.WorkerStatusRunning || got.Result != nil {
			t.Fatalf("settled before runtime exit: %+v", got)
		}
		actions := []struct {
			name string
			run  func() (bool, error)
		}{
			{"retry", func() (bool, error) { return q.Retry(ctx, task, errors.New("provider failed")) }},
			{"complete", func() (bool, error) { return q.Complete(ctx, task, api.WorkerResult{Status: "complete"}) }},
			{"fail", func() (bool, error) { return q.Fail(ctx, task, errors.New("provider failed")) }},
			{"park", func() (bool, error) { return q.Park(ctx, task) }},
			{"self cancel", func() (bool, error) { return q.RequestClaimCancellation(ctx, task) }},
			{"renew", func() (bool, error) { return q.RenewClaim(ctx, id, task.ClaimToken) }},
		}
		for _, a := range actions {
			won, err := a.run()
			testutil.FailErr(t, a.name, err)
			if won {
				t.Errorf("%s defeated cancellation intent", a.name)
			}
		}
		return nil
	}
	q.SetRunningCancel(callback)
	result := &api.WorkerResult{Status: "canceled", Summary: "Stopped by the user"}
	testutil.FailErr(t, "cancel worker", q.Cancel(t.Context(), id, result))
	testutil.FailErr(t, "repeat cancellation settlement", q.FinishCanceled(t.Context(), id, &api.WorkerResult{Status: "canceled", Summary: "Duplicate settlement"}))
	got, _ := q.reads.Get(id)
	if got.Status != api.WorkerStatusCanceled || got.Attempt != 1 || got.Error != "" || got.Failure != nil || got.Result.Summary != result.Summary {
		t.Fatalf("canceled worker: %+v", got)
	}

	var results, attempts int
	testutil.FailErr(t, "count terminal results", q.store.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM worker_results WHERE worker_job_id = ?", id).Scan(&results))
	testutil.FailErr(t, "count canceled attempts", q.store.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM worker_attempts WHERE worker_job_id = ? AND status = 'canceled'", id).Scan(&attempts))
	if results != 1 || attempts != 1 {
		t.Fatalf("results=%d canceled attempts=%d", results, attempts)
	}

}

func TestBatchStopFencesEveryWorkerBeforeJoining(t *testing.T) {
	for _, scope := range []string{"session", "workflow"} {
		t.Run(scope, func(t *testing.T) {
			q := newTestQueue(t, 2, testdbseed.DefaultProjectID)
			testdbseed.InsertWorkflowRun(t, q.store.db, "run", "parent", testdbseed.DefaultProjectID)
			q.SetWorkflowDomains(&WorkflowDomains{Runs: allowAllWorkflowRuns{}, Tasks: allowAllWorkflowRuns{}})
			for range 2 {
				_, err := q.Enqueue(t.Context(), api.WorkerTask{
					ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID,
					WorkflowRunID: "run", AgentType: "implementer", Prompt: "fixture", Brief: "fixture",
				})
				testutil.FailErr(t, "enqueue batch worker", err)
			}
			claims := []*api.WorkerTask{claimCancellationWorker(t, q), claimCancellationWorker(t, q)}
			joins := 0
			q.SetRunningCancel(func(ctx context.Context, _ string) error {
				joins++
				for _, task := range claims {
					won, err := q.Retry(ctx, task, errors.New("provider failed during stop"))
					testutil.FailErr(t, "retry during batch stop", err)
					if won {
						t.Fatal("worker retried while its batch was stopping")
					}
				}
				return nil
			})
			var err error
			if scope == "session" {
				err = (&CancelService{Queue: q, Tasks: q.reads}).AbortAllWorkers(t.Context(), "parent", testdbseed.DefaultProjectID, "stopped")
			} else {
				err = (&RunStopService{Queue: q, Tasks: q.reads}).CancelWorkersByRunID(t.Context(), "run", "stopped")
			}
			testutil.FailErr(t, "stop batch", err)
			if joins != 2 {
				t.Fatalf("joined %d workers, want 2", joins)
			}
			for _, task := range claims {
				got, _ := q.reads.Get(task.ID)
				if got.Status != api.WorkerStatusCanceled || got.Attempt != 1 {
					t.Fatalf("batch worker: %+v", got)
				}
			}
		})
	}
}

func TestSessionStopFencesWorkerAdmissionAndSettlement(t *testing.T) {

	q := cancellationQueue(t)
	id := enqueueCancellationWorker(t, q)
	setter := q
	setter.SetSessionAdmission(func(context.Context, string, func() error) error { return lifecycle.ErrStopping })
	if _, err := q.ClaimNext(t.Context(), ClaimRequest{}); !errors.Is(err, lifecycle.ErrStopping) {
		t.Fatalf("claim during stop: %v", err)
	}
	got, _ := q.reads.Get(id)
	if got.Attempt != 0 {
		t.Fatalf("stop created attempt: %+v", got)
	}
	setter.SetSessionAdmission(nil)
	task := claimCancellationWorker(t, q)
	setter.SetSessionAdmission(func(context.Context, string, func() error) error { return lifecycle.ErrStopping })
	actions := []func() (bool, error){
		func() (bool, error) { return q.Retry(t.Context(), task, errors.New("provider")) },
		func() (bool, error) { return q.Complete(t.Context(), task, api.WorkerResult{Status: "complete"}) },
		func() (bool, error) { return q.Fail(t.Context(), task, errors.New("provider")) },
		func() (bool, error) { return q.Park(t.Context(), task) },
	}
	for _, action := range actions {
		won, err := action()
		if won || !errors.Is(err, lifecycle.ErrStopping) {
			t.Fatalf("stop admission: won=%v err=%v", won, err)
		}
	}
	won, err := q.RequestClaimCancellation(t.Context(), task)
	testutil.FailErr(t, "settle stopped worker", err)
	testutil.FailErr(t, "finish stopped worker", q.FinishCanceled(t.Context(), task.ID, nil))
	if !won {
		t.Fatal("stop blocked cancellation")
	}

}

func TestCancellationIntentSurvivesInterruptedRuntimeCleanup(t *testing.T) {

	for _, state := range []string{"pending", "running", "waiting", "held"} {
		t.Run(state, func(t *testing.T) {
			q := cancellationQueue(t)
			admitted := api.WorkerStatusPending
			if state == "held" {
				admitted = api.WorkerStatusHeld
			}
			id := enqueueCancellationWorkerIn(t, q, admitted)
			if state == "running" || state == "waiting" {
				task := claimCancellationWorker(t, q)
				if state == "waiting" {
					_, err := q.Park(t.Context(), task)
					testutil.FailErr(t, "park worker", err)
				}
			}
			_, err := q.RequestCancellation(t.Context(), id, askedByPerson())
			testutil.FailErr(t, "persist stop intent", err)
			if state == "running" {
				expireCancellationClaim(t, q, id)
			}

			q = NewSQLServices(q.store.db, 1).Queue

			recovered, err := q.RecoverExpiredClaims(t.Context())
			testutil.FailErr(t, "recover cancellation", err)
			got, _ := q.reads.Get(id)
			if len(recovered) != 1 || got.Status != api.WorkerStatusCanceled || got.Result == nil || got.Result.ChangeReport == nil {
				t.Fatalf("recovery=%+v task=%+v", recovered, got)
			}
			again, err := q.RecoverExpiredClaims(t.Context())
			testutil.FailErr(t, "repeat recovery", err)
			if len(again) != 0 {
				t.Fatalf("duplicate recovery: %+v", again)
			}
		})
	}

}

func TestLeaseRecoveryHonorsSessionStop(t *testing.T) {

	for _, attempt := range []int{1, maxWorkerExecutionAttempts} {
		t.Run(fmt.Sprintf("attempt%d", attempt), func(t *testing.T) {
			q := cancellationQueue(t)
			id := enqueueCancellationWorker(t, q)
			task := claimCancellationWorker(t, q)
			for task.Attempt < attempt {
				_, err := q.Retry(t.Context(), task, errors.New("transient failure"))
				testutil.FailErr(t, "advance worker attempt", err)
				task = claimCancellationWorker(t, q)
			}
			expireCancellationClaim(t, q, id)
			q.SetSessionAdmission(func(context.Context, string, func() error) error { return lifecycle.ErrStopping })
			recovered, err := q.RecoverExpiredClaims(t.Context())
			testutil.FailErr(t, "recover lease during stop", err)
			got, _ := q.reads.Get(id)
			if len(recovered) != 1 || got.Status != api.WorkerStatusCanceled || got.Attempt != attempt || got.Error != "" {
				t.Fatalf("stopped lease recovery=%+v task=%+v", recovered, got)
			}
		})
	}

}

type cancellationOutcomeExecutor struct {
	cancel context.CancelFunc
	err    error
	result api.WorkerResult
}

func (e cancellationOutcomeExecutor) Execute(context.Context, api.WorkerTask, WorkerRunContext) (api.WorkerResult, error) {
	if e.cancel != nil {
		e.cancel()
	}
	return e.result, e.err
}
func (cancellationOutcomeExecutor) AbortWorkerRuntime(context.Context, api.WorkerTask) error {
	return nil
}

func TestPollerCancellationOutranksProviderOutcome(t *testing.T) {
	for _, runErr := range []error{nil, errors.New("provider failure"), fmt.Errorf("stopped: %w", lifecycle.ErrStopping)} {
		t.Run(fmt.Sprint(runErr), func(t *testing.T) {
			q := cancellationQueue(t)
			id := enqueueCancellationWorker(t, q)
			task := claimCancellationWorker(t, q)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			executor := cancellationOutcomeExecutor{cancel: cancel, err: runErr, result: api.WorkerResult{Status: "complete"}}
			if errors.Is(runErr, lifecycle.ErrStopping) {
				executor.cancel = nil
			}
			poller := NewLocalWorkerPoller(q, q.reads, executor, DefaultWorkersConfig(), discardOutcomeRecorder{})
			poller.execute(ctx, task)
			got, _ := q.reads.Get(id)
			if got.Status != api.WorkerStatusCanceled || got.Attempt != 1 {
				t.Fatalf("canceled outcome: %+v", got)
			}
		})
	}
	if executionErrorRetryable(lifecycle.ErrStopping) {
		t.Fatal("session stop is retryable")
	}
	if executionErrorRetryable(&failure.ProviderEmptyCompletionError{Retryable: false, Attempts: 2}) {
		t.Fatal("exhausted response budget is retryable")
	}
}

func TestSQLClaimConcurrencyCapIsAtomic(t *testing.T) {
	q := cancellationQueue(t)
	enqueueCancellationWorker(t, q)
	enqueueCancellationWorker(t, q)
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() { defer wg.Done(); _, err := q.ClaimNext(t.Context(), ClaimRequest{}); errs <- err }()
	}
	wg.Wait()
	close(errs)
	won := 0
	for err := range errs {
		if err == nil {
			won++
		} else if !errors.Is(err, ErrMaxWorkers) {
			testutil.FailErr(t, "concurrent claim", err)
		}
	}
	if won != 1 {
		t.Fatalf("concurrent claims=%d want 1", won)
	}
}

func TestStopFailureRetainsCancellationIntent(t *testing.T) {

	q := cancellationQueue(t)
	id := enqueueCancellationWorker(t, q)
	task := claimCancellationWorker(t, q)
	cleanupErr := errors.New("runtime did not exit")
	q.SetRunningCancel(func(context.Context, string) error { return cleanupErr })
	if err := q.Cancel(t.Context(), id, nil); !errors.Is(err, cleanupErr) {
		t.Fatalf("stop error=%v", err)
	}
	got, _ := q.reads.Get(id)
	if got.Status != api.WorkerStatusRunning || got.Result != nil {
		t.Fatalf("failed join settled worker: %+v", got)
	}
	won, err := q.Retry(t.Context(), task, errors.New("late provider error"))
	testutil.FailErr(t, "retry after failed join", err)
	if won {
		t.Fatal("failed join lost cancellation fence")
	}
	expireCancellationClaim(t, q, id)
	if _, err := q.RecoverExpiredClaims(t.Context()); !errors.Is(err, cleanupErr) {
		t.Fatalf("recovery skipped surviving runtime: %v", err)
	}
	got, _ = q.reads.Get(id)
	if got.Status != api.WorkerStatusRunning || got.Result != nil {
		t.Fatalf("failed recovery join settled worker: %+v", got)
	}
	cleanupErr = nil
	recovered, err := q.RecoverExpiredClaims(t.Context())
	testutil.FailErr(t, "recover released runtime", err)
	if len(recovered) != 1 || recovered[0].Status != api.WorkerStatusCanceled {
		t.Fatalf("released runtime recovery=%+v", recovered)
	}

}

func stopRequested(t *testing.T, queue *SQLQueue, jobID string) bool {
	t.Helper()
	state, err := readJobStopState(t.Context(), queue, queue.reads, jobID)
	testutil.FailErr(t, "read stop state", err)
	return state.fenced
}

func expireCancellationClaim(t *testing.T, q *SQLQueue, id string) {
	t.Helper()
	past := time.Now().Add(-time.Minute).UTC()

	_, err := q.store.db.ExecContext(t.Context(), "UPDATE worker_jobs SET lease_expires_at = ? WHERE id = ?", past.Format(time.RFC3339Nano), id)
	testutil.FailErr(t, "expire cancellation claim", err)
}

func TestCancellationReportObservesDrainedRuntime(t *testing.T) {
	q := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent", "child")
	id := enqueueCancellationWorker(t, q)
	claimCancellationWorker(t, q)
	testutil.FailErr(t, "bind child", q.SetChildSessionID(t.Context(), id, "child"))
	joined := false
	observed := false
	q.SetRunningCancel(func(context.Context, string) error { joined = true; return nil })
	service := &CancelService{Queue: q, Tasks: q.reads, Reports: ChangeReportDeps{Messages: func(context.Context, string) ([]api.Message, error) {
		if !joined {
			t.Error("cancellation report observed before runtime exit")
		}
		observed = true
		return nil, nil
	}}}
	_, err := service.CancelJob(t.Context(), id, "user stopped")
	testutil.FailErr(t, "cancel and report", err)
	if !observed {
		t.Fatal("cancellation did not observe child after join")
	}
}

func TestSelfCancellationReleasesChildBoundDuringExecution(t *testing.T) {
	q := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent", "new-child")
	id := enqueueCancellationWorker(t, q)
	task := claimCancellationWorker(t, q)
	testutil.FailErr(t, "bind child after claim", q.SetChildSessionID(t.Context(), id, "new-child"))
	executor := &parkedRuntimeExecutor{}
	observed := false
	q.SetCancellationReports(ChangeReportDeps{Messages: func(_ context.Context, child string) ([]api.Message, error) {
		if child != "new-child" || executor.stopped != child {
			t.Errorf("observed child %q before runtime release %q", child, executor.stopped)
		}
		observed = true
		return nil, nil
	}})
	poller := NewLocalWorkerPoller(q, q.reads, executor, DefaultWorkersConfig(), discardOutcomeRecorder{})
	poller.settleCancellation(t.Context(), task, nil)
	if executor.stopped != "new-child" {
		t.Fatalf("released child=%q", executor.stopped)
	}
	got, _ := q.reads.Get(id)
	if !observed || got.Result == nil || got.Result.ChangeReport == nil {
		t.Fatalf("self cancellation lost observations: %+v", got)
	}
}

func TestCancellationFencesRetainDeadlinesAndSeparateReleaseTimeouts(t *testing.T) {
	type contextKey struct{}
	callerDeadline := time.Now().Add(time.Second)
	parent, cancelParent := context.WithCancel(context.WithValue(t.Context(), contextKey{}, "fact"))
	cancelParent()
	fence, cancelFence := cancellationFenceContext(parent)
	defer cancelFence()
	if fence.Err() != nil || fence.Value(contextKey{}) != "fact" {
		t.Fatal("fencing lost request facts or retained caller cancellation")
	}
	boundedParent, cancelBoundedParent := context.WithDeadline(t.Context(), callerDeadline)
	defer cancelBoundedParent()
	bounded, cancelBounded := cancellationFenceContext(boundedParent)
	defer cancelBounded()
	if deadline, ok := bounded.Deadline(); !ok || deadline != callerDeadline {
		t.Fatal("fencing widened its caller's release deadline")
	}
	standalone, cancelStandalone := cancellationFenceContext(context.Background())
	defer cancelStandalone()
	if _, ok := standalone.Deadline(); !ok {
		t.Fatal("detached fencing has no deadline")
	}
	expired, cancelExpired := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancelExpired()
	failure := &cancellationFenceError{err: context.DeadlineExceeded}
	if isWorkerReleaseTimeout(expired, failure) {
		t.Fatal("failed cancellation fence was accepted as pending runtime release")
	}
	if !errors.Is(failure, context.DeadlineExceeded) {
		t.Fatal("fence failure lost its cause")
	}
	if !isWorkerReleaseTimeout(expired, errWorkerReleaseTimeout) {
		t.Fatal("physical release timeout lost deferred settlement")
	}
}

func askedByPerson() workerrecords.Stop {
	return workerrecords.NewStop(workerrecords.StopByPerson, "")
}

func TestInvestigationAssignmentTransaction(t *testing.T) {
	ctx := t.Context()
	q := newTestQueue(t, 1, testdbseed.DefaultProjectID, "manager", "reviewer", "next")
	enqueue := func() api.WorkerTask {
		t.Helper()
		id, err := q.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{ParentSessionID: "manager", AgentType: "implementer", Brief: "review", Prompt: "review", ExecutionTarget: api.ExecutionTargetLocal})
		testutil.FailErr(t, "q.EnqueueWithProjectID failed", err)
		_, err = q.ClaimNext(ctx, ClaimRequest{ClaimedBy: "runner", ExecutionTarget: api.ExecutionTargetLocal})
		testutil.FailErr(t, "q.ClaimNext failed", err)
		if err = q.SetChildSessionID(ctx, id, "reviewer"); err != nil {
			testutil.FailErr(t, "q.SetChildSessionID failed", err)
		}
		task, ok, err := q.reads.ReadTask(ctx, id)
		if err != nil || !ok || task.ClaimToken == "" || task.Attempt < 1 {
			t.Fatalf("missing assignment %v", err)
		}
		return *task
	}
	current := enqueue()
	require := func(task api.WorkerTask, result string, want bool) {
		t.Helper()
		published := false
		err := q.store.guardInvestigation(ctx, task, result, func() error { published = true; return nil })
		if published != want || (err == nil) != want {
			t.Fatalf("attempt=%d state=%v published=%v error=%v", task.Attempt, task.Status, published, err)
		}
	}
	require(current, "", true)
	stale := current
	stale.Attempt++
	require(stale, "", false)
	stale = current
	stale.ClaimToken = "retired"
	require(stale, "", false)
	// Changing the child while a handoff is being reviewed invalidates it.
	if err := q.SetChildSessionID(ctx, current.ID, "next"); err != nil {
		testutil.FailErr(t, "q.SetChildSessionID failed", err)
	}
	require(current, "", false)
	if err := q.SetChildSessionID(ctx, current.ID, "reviewer"); err != nil {
		testutil.FailErr(t, "q.SetChildSessionID failed", err)
	}
	// A concurrent completion must see the original claim unmodified and
	// cannot settle it until the publication owner releases the store writer.
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	publisher, interrupt := context.WithCancel(ctx)
	defer interrupt()
	stats := q.store.db.(*db.Store)
	waited := stats.Stats().Writer.WaitCount
	go func() {
		done <- q.store.guardInvestigation(publisher, current, "", func() error { close(entered); <-release; return nil })
	}()
	<-entered
	stop, cancel := context.WithCancel(ctx)
	cancel()
	if err := q.store.guardInvestigation(stop, current, "", func() error { t.Fatal("canceled publish"); return nil }); err == nil {
		t.Fatal("cancellation")
	}
	interrupt()
	turnover := make(chan error, 1)
	go func() { turnover <- q.SetChildSessionID(ctx, current.ID, "next") }()
	for stats.Stats().Writer.WaitCount == waited {
		select {
		case err := <-turnover:
			close(release)
			t.Fatal("assignment changed under publication", err)
		default:
			runtime.Gosched()
		}
	}
	if stats.Stats().Writer.InUse != 1 {
		close(release)
		t.Fatal("writer released before publication")
	}
	close(release)
	testutil.FailErr(t, "publish investigation", <-done)
	testutil.FailErr(t, "replace investigator", <-turnover)
	require(current, "", false)
	if err := q.SetChildSessionID(ctx, current.ID, "reviewer"); err != nil {
		testutil.FailErr(t, "q.SetChildSessionID failed", err)
	}
	if ok, err := q.Complete(ctx, &current, api.WorkerResult{Status: "complete"}); !ok || err != nil {
		t.Fatal(ok, err)
	}
	require(current, "", false)
	current.Status = api.WorkerStatusComplete
	var result string
	if err := q.store.db.QueryRowContext(ctx, "SELECT id FROM worker_results WHERE worker_job_id=?", current.ID).Scan(&result); err != nil {
		testutil.FailErr(t, "q.store.db.QueryRowContext failed", err)
	}
	require(current, result, true)
	require(current, "foreign", false)
	stale = current
	stale.Attempt++
	require(stale, result, false)
	// The worker goes on with the same session. Its finished round keeps its
	// result, and the assignment that ended cannot be provisioned again.
	next := enqueue()
	require(current, result, true)
	require(current, "", false)
	require(next, "", true)
	require(next, result, false)
}

// resumeRun lets the workers of the paused run go, as going on does.
func resumeRun(t *testing.T, database db.Handle) error {
	t.Helper()
	_, err := database.ExecContext(t.Context(), `UPDATE workflow_runs SET status = 'running' WHERE id = 'run'`)
	return err
}

func pauseHold(status api.WorkerStatus) string {
	if status == api.WorkerStatusHeld {
		return string(workerstate.HeldByPause)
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
