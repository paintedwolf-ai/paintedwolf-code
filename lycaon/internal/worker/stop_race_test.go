package worker

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerEnqueueRejectedBySessionStopAdmission(t *testing.T) {
	queue := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent")
	queue.SetSessionAdmission(func(context.Context, string, func() error) error {
		return lifecycle.ErrStopping
	})
	_, err := queue.Enqueue(t.Context(), api.WorkerTask{AgentType: "implementer",
		Prompt:          "fixture",
		Brief:           "fixture",
		ParentSessionID: "parent",
		ProjectID:       testdbseed.DefaultProjectID,
	})
	if !errors.Is(err, lifecycle.ErrStopping) {
		t.Fatalf("enqueue error = %v, want session stopping", err)
	}
	jobs, listErr := queue.reads.ListBySession(t.Context(), testdbseed.DefaultProjectID, "parent", api.WorkerStatusPending)
	testutil.FailErr(t, "list rejected worker admission", listErr)
	if len(jobs) != 0 {
		t.Fatalf("jobs = %+v, want no durable worker after rejected admission", jobs)
	}
}

type cancelOnClaimQueue struct {
	WorkerQueue
	base *SQLQueue
}

func (q *cancelOnClaimQueue) ClaimNext(ctx context.Context, req ClaimRequest) (*api.WorkerTask, error) {
	task, err := q.WorkerQueue.ClaimNext(ctx, req)
	if err != nil {
		return nil, err
	}
	if err := q.base.Cancel(ctx, task.ID, nil); err != nil {
		return nil, err
	}
	return task, nil
}

type countingStartExecutor struct {
	calls atomic.Int32
}

func (e *countingStartExecutor) Execute(context.Context, api.WorkerTask, WorkerRunContext) (api.WorkerResult, error) {
	e.calls.Add(1)
	return api.WorkerResult{Status: "complete"}, nil
}

type joinProbeExecutor struct {
	started  chan struct{}
	canceled chan struct{}
	release  chan struct{}
	aborted  atomic.Int32
}

func (e *joinProbeExecutor) Execute(ctx context.Context, _ api.WorkerTask, _ WorkerRunContext) (api.WorkerResult, error) {
	close(e.started)
	<-ctx.Done()
	close(e.canceled)
	<-e.release
	return api.WorkerResult{}, ctx.Err()
}

func TestPollerDoesNotExecuteJobCanceledBetweenClaimAndRegistration(t *testing.T) {
	ctx := context.Background()
	base := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent")
	queue := &cancelOnClaimQueue{WorkerQueue: base, base: base}
	executor := &countingStartExecutor{}
	poller := NewLocalWorkerPoller(queue, base.reads, executor, DefaultWorkersConfig(), discardOutcomeRecorder{})
	base.SetRunningCancel(poller.Abort)
	id, err := base.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{AgentType: "implementer",
		Prompt:          "fixture",
		Brief:           "fixture",
		ParentSessionID: "parent",
		ProjectID:       testdbseed.DefaultProjectID,
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue worker", err)

	poller.claimAvailable(ctx)
	poller.inflight.Wait()
	if calls := executor.calls.Load(); calls != 0 {
		t.Fatalf("executor calls = %d, want zero", calls)
	}
	task, ok := base.reads.Get(id)
	if !ok || task.Status != api.WorkerStatusCanceled {
		t.Fatalf("worker = %+v, want canceled", task)
	}
}

func TestPollerAbortWaitsForExecutionExit(t *testing.T) {
	ctx := context.Background()
	queue := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent")
	executor := &joinProbeExecutor{
		started: make(chan struct{}), canceled: make(chan struct{}), release: make(chan struct{}),
	}
	poller := NewLocalWorkerPoller(queue, queue.reads, executor, DefaultWorkersConfig(), discardOutcomeRecorder{})
	queue.SetRunningCancel(poller.Abort)
	id, err := queue.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{AgentType: "implementer",
		Prompt:          "fixture",
		Brief:           "fixture",
		ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID,
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue worker", err)
	poller.claimAvailable(ctx)
	<-executor.started

	cancelDone := make(chan error, 1)
	go func() { cancelDone <- queue.Cancel(ctx, id, nil) }()
	<-executor.canceled
	select {
	case err := <-cancelDone:
		t.Fatalf("cancel returned before worker execution unwound: %v", err)
	default:
	}
	if executor.aborted.Load() != 0 {
		t.Fatalf("AbortWorkerRuntime ran %d times before execution exited", executor.aborted.Load())
	}
	close(executor.release)
	testutil.FailErr(t, "cancel worker", <-cancelDone)
	if executor.aborted.Load() != 1 {
		t.Fatalf("AbortWorkerRuntime calls = %d, want 1 after execution exited", executor.aborted.Load())
	}
	poller.cancelMu.Lock()
	registered := poller.cancels[id]
	poller.cancelMu.Unlock()
	if registered != nil {
		t.Fatal("completed execution remained registered")
	}
}

func TestPollerAbortHonorsCallerCancellation(t *testing.T) {
	queue := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent")
	executor := &joinProbeExecutor{
		started: make(chan struct{}), canceled: make(chan struct{}), release: make(chan struct{}),
	}
	poller := NewLocalWorkerPoller(queue, queue.reads, executor, DefaultWorkersConfig(), discardOutcomeRecorder{})
	id, err := queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{AgentType: "implementer",
		Prompt:          "fixture",
		Brief:           "fixture",
		ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID,
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue worker", err)
	poller.claimAvailable(t.Context())
	<-executor.started

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := poller.Abort(ctx, id); !errors.Is(err, context.Canceled) {
		t.Fatalf("abort error = %v, want context canceled", err)
	}
	<-executor.canceled
	close(executor.release)
	poller.inflight.Wait()
}

func (*countingStartExecutor) AbortWorkerRuntime(context.Context, api.WorkerTask) error { return nil }

func (e *joinProbeExecutor) AbortWorkerRuntime(context.Context, api.WorkerTask) error {
	e.aborted.Add(1)
	return nil
}

// Stopping a worker that is asking removes its unanswered question, so its
// next round does not suspend on it.
func TestStopRemovesTheWorkersQuestion(t *testing.T) {
	f := newWorkerToolsFixture(t)
	f.claimRound(t, "job-1")
	q := db.New(f.db)
	testutil.FailErr(t, "ask", q.UpsertWorkerDecision(t.Context(), db.UpsertWorkerDecisionParams{
		ChildSessionID: "child", JobID: "job-1", DecisionJson: `{"question":"which parser?"}`, CreatedAt: "2026-11-14T00:00:00Z", ID: "dec-1",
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

type unreadChats struct{ err error }

func (c *unreadChats) Get(_ context.Context, id string) (*api.Session, error) {
	if c.err != nil {
		return nil, c.err
	}
	return &api.Session{ID: id, ParentSessionID: "chat", RootSessionID: "chat"}, nil
}

// A round whose chat cannot be read is neither started nor ended, and costs no
// attempt. The queue's next pass starts it once the chat is known, unless that
// chat is stopping.
func TestARoundWaitsUntilItsChatIsKnown(t *testing.T) {
	queue := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent")
	chats := &unreadChats{err: errors.New("chat unavailable")}
	gate := lifecycle.New(chats)
	queue.SetSessionAdmission(gate.WithSessionTreeAdmission)
	task := api.WorkerTask{
		AgentType: "implementer", Prompt: "fixture", Brief: "fixture",
		ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal,
	}
	var held *runstate.NotWrittenError
	if _, err := queue.Enqueue(t.Context(), task); !errors.As(err, &held) || !errors.Is(err, chats.err) {
		t.Fatalf("enqueue with unreadable chat = %v", err)
	}
	chats.err = nil
	id, err := queue.Enqueue(t.Context(), task)
	testutil.FailErr(t, "enqueue worker", err)
	gate.Forget("parent")
	executor := &countingStartExecutor{}
	poller := NewLocalWorkerPoller(queue, queue.reads, executor, DefaultWorkersConfig(), discardOutcomeRecorder{})
	pass := func(when string, starts int32, attempts int) {
		t.Helper()
		testutil.FailErr(t, "maintain the queue", poller.maintain(t.Context()))
		poller.claimAvailable(t.Context())
		poller.inflight.Wait()
		job, ok := queue.reads.Get(id)
		if !ok || executor.calls.Load() != starts || job.Attempt != attempts || (job.Status == api.WorkerStatusPending) != (starts == 0) {
			t.Fatalf("%s: %d starts, job %+v", when, executor.calls.Load(), job)
		}
	}
	flight, _ := gate.Begin("chat")
	chats.err = errors.New("store unavailable")
	for range maxWorkerExecutionAttempts + 1 {
		pass("while its chat cannot be read", 0, 0)
	}
	chats.err = nil
	pass("while its chat is stopping", 0, 0)
	gate.Finish("chat", flight, nil)
	pass("once its chat is known", 1, 1)
}
