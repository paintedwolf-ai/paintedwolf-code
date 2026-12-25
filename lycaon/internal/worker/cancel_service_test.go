package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCancelServiceReturnsChangeReportAndEnvelope(t *testing.T) {
	ctx := context.Background()
	mgr, queue, _, _ := newExecutionStack(t)
	dir := t.TempDir()
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(dir, "README.md"), []byte("base\n"), 0o644))
	gittest.InitCommit(t, dir, "init")

	parent, err := mgr.Chats.CreateForProject(ctx, testdbseed.DefaultProjectID, api.SessionPostureBuild)
	testutil.FailErr(t, "Create parent", err)

	jobID, err := queue.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
		ParentSessionID: parent.ID,
		ProjectID:       testdbseed.DefaultProjectID,
		WorkspacePath:   dir,
		AgentType:       "implementer",
		Prompt:          "edit readme",
		Brief:           "fixture",
		Scope:           &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"README.md"}},
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "Enqueue", err)

	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		testutil.FailErr(t, "WriteFile", err)
	}

	svc := &CancelService{
		Queue:         queue,
		Tasks:         queue.reads,
		Events:        mgr.Coordinator.Workers,
		Graceful:      mgr.Workers.Cancel,
		Cancellations: mgr.Workers.Cancellations,
		Reports: ChangeReportDeps{
			Messages: func(context.Context, string) ([]api.Message, error) { return nil, nil },
		},
	}
	out, err := svc.CancelForSession(ctx, parent.ID, jobID, "wrong scope")
	testutil.FailErr(t, "CancelForSession", err)
	if out.Status != api.WorkerStatusCanceled {
		t.Fatalf("status = %q", out.Status)
	}

	msgs, err := mgr.Runner.Transcript.GetMessages(ctx, parent.ID)
	testutil.FailErr(t, "GetMessages", err)
	if len(msgs) != 3 {
		t.Fatalf("messages = %d want immutable dispatch pair + single append-only completion row", len(msgs))
	}
	if msgs[0].Role != api.MessageRoleAssistant || len(msgs[0].ToolCalls) != 1 || msgs[0].ToolCalls[0].Name != "task" {
		t.Fatalf("messages = %+v want assistant task call first", msgs)
	}
	dispatch := msgs[1]
	if dispatch.Role != api.MessageRoleTool || dispatch.ToolResult == nil || dispatch.WorkerSummary != nil {
		t.Fatalf("persisted dispatch row mutated: %+v", dispatch)
	}
	if dispatch.ToolResult.AssistantMessageID != msgs[0].ID || dispatch.ToolResult.ToolCallID != msgs[0].ToolCalls[0].ID {
		t.Fatalf("canonical pair is not linked: call=%+v dispatch=%+v", msgs[0], dispatch)
	}
	completion := msgs[2]
	if !api.IsWorkerCompletionRecordMessage(completion) || completion.WorkerID != jobID || completion.WorkerSummary == nil {
		t.Fatalf("append-only completion row malformed: %+v", completion)
	}
	if completion.WorkerSummary.Status != api.WorkerSummaryStatusCanceled {
		t.Fatalf("worker_summary.status = %q", completion.WorkerSummary.Status)
	}
	if !strings.Contains(completion.WorkerSummary.Envelope, "state=\"canceled\"") || strings.Contains(completion.WorkerSummary.Envelope, jobID) {
		t.Fatalf("tool envelope = %q", completion.WorkerSummary.Envelope)
	}
	page, err := mgr.Runner.Transcript.GetTranscriptPage(ctx, parent.ID, api.TranscriptPageQuery{Limit: 10})
	testutil.FailErr(t, "GetTranscriptPage", err)
	if len(page.Messages) != 3 || page.Messages[1].ID != dispatch.ID ||
		page.Messages[1].WorkerSummary == nil || page.Messages[1].WorkerSummary.Status != api.WorkerSummaryStatusCanceled ||
		!strings.Contains(page.Messages[1].WorkerSummary.Envelope, "state=\"canceled\"") {
		t.Fatalf("projected client card missing canceled summary: %+v", page.Messages)
	}
}

func TestCancelServiceRejectsForeignSession(t *testing.T) {
	ctx := context.Background()
	_, queue, _, _ := newExecutionStack(t)
	testdbseed.InsertSession(t, queue.store.db, "other-session", testdbseed.DefaultProjectID)
	dir := t.TempDir()
	jobID, err := queue.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
		ParentSessionID: "other-session",
		ProjectID:       testdbseed.DefaultProjectID,
		WorkspacePath:   dir,
		AgentType:       "implementer",
		Prompt:          "work",
		Brief:           "fixture",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "Enqueue", err)

	svc := &CancelService{Queue: queue, Tasks: queue.reads}
	for id, want := range map[string]policycode.Code{
		jobID:         policycode.WorkerCancelSessionMismatch,
		"missing-job": policycode.WorkerCancelNotFound,
	} {
		_, err := svc.CancelForSession(ctx, "sess-a", id, "")
		if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != want {
			t.Fatalf("cancel %s = %v, want %s", id, err, want)
		}
	}
}

type slowUnwindingExecutor struct {
	started      chan struct{}
	release      chan struct{}
	abortedCount atomic.Int32
}

func (e *slowUnwindingExecutor) Execute(ctx context.Context, _ api.WorkerTask, _ WorkerRunContext) (api.WorkerResult, error) {
	close(e.started)
	<-ctx.Done()
	<-e.release
	return api.WorkerResult{Status: "complete", Summary: "late completion after cancel"}, nil
}

func (e *slowUnwindingExecutor) AbortWorkerRuntime(context.Context, api.WorkerTask) error {
	e.abortedCount.Add(1)
	return nil
}

type recordingOutcomeRecorder struct {
	completed atomic.Int32
	delivered atomic.Int32
}

func (r *recordingOutcomeRecorder) OnWorkerComplete(_ context.Context, _ string, res api.WorkerResult) error {
	if res.Status == "canceled" {
		r.completed.Add(1)
	}
	return nil
}

func (r *recordingOutcomeRecorder) OnWorkerFailed(context.Context, string, error) error {
	return nil
}

func (r *recordingOutcomeRecorder) OnOutcomeDelivered(context.Context, api.WorkerTask) {
	r.delivered.Add(1)
}

func expireRuntimeRelease(q *SQLQueue, poller *LocalWorkerPoller) {
	q.SetRunningCancel(func(ctx context.Context, jobID string) error {
		if _, limited := ctx.Deadline(); !limited {
			return errors.New("the wait for a stopped worker has no limit")
		}
		// Start with an expired deadline after the durable cancellation fence.
		releaseCtx, cancel := context.WithDeadline(ctx, time.Now())
		defer cancel()
		return poller.Abort(releaseCtx, jobID)
	})
}

func TestAbortBoundsSlowWorkerAndPollerSettlesLateExit(t *testing.T) {
	for name, abort := range map[string]func(context.Context, *CancelService) error{
		"chat with a limit": func(ctx context.Context, svc *CancelService) error {
			ctx, cancel := context.WithTimeout(ctx, time.Hour)
			defer cancel()
			return svc.AbortAllWorkers(ctx, "parent", testdbseed.DefaultProjectID, "user stopped")
		},
		"project": func(ctx context.Context, svc *CancelService) error {
			return svc.AbortWorkersForProject(ctx, testdbseed.DefaultProjectID, "project deletion")
		},
	} {
		t.Run(name, func(t *testing.T) { requireAbortBoundsSlowWorker(t, abort) })
	}
}

// A chat goes only after its workers, so ending them gets no limit of its own.
func TestAbortOfAChatWaitsWithoutALimitOfItsOwn(t *testing.T) {
	q := cancellationQueue(t)
	enqueueCancellationWorker(t, q)
	claimCancellationWorker(t, q)
	limited, stopped := false, false
	q.SetRunningCancel(func(ctx context.Context, _ string) error {
		_, limited = ctx.Deadline()
		stopped = true
		return nil
	})
	svc := &CancelService{Queue: q, Tasks: q.reads}
	testutil.FailErr(t, "abort the workers of a chat", svc.AbortAllWorkers(t.Context(), "parent", testdbseed.DefaultProjectID, "session deleted"))
	if !stopped || limited {
		t.Fatalf("stopped = %v, limited = %v; want a stop without a limit", stopped, limited)
	}
}

func requireAbortBoundsSlowWorker(t *testing.T, abort func(context.Context, *CancelService) error) {
	t.Helper()
	q := cancellationQueue(t)
	exec := &slowUnwindingExecutor{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	outcomes := &recordingOutcomeRecorder{}
	poller := NewLocalWorkerPoller(q, q.reads, exec, DefaultWorkersConfig(), outcomes)
	expireRuntimeRelease(q, poller)

	id := enqueueCancellationWorker(t, q)
	poller.claimAvailable(t.Context())
	<-exec.started

	svc := &CancelService{Queue: q, Tasks: q.reads}
	testutil.FailErr(t, "abort with release timeout", abort(t.Context(), svc))

	// A second sweep after timeout returns immediately without blocking or finalizing early.
	testutil.FailErr(t, "repeat the abort after timeout", abort(t.Context(), svc))

	// While the worker goroutine is still unwinding, the job remains running with
	// cancellation requested and maintenance does not block or double-settle it.
	during, ok := q.reads.Get(id)
	if !ok || during.Status != api.WorkerStatusRunning || !isJobCancellationRequested(t.Context(), q, q.reads, id) {
		t.Fatalf("worker during slow unwind = %+v, want running with cancellation requested", during)
	}
	expireCancellationClaim(t, q, id)
	testutil.FailErr(t, "maintain while worker still active", poller.maintain(t.Context()))
	if got := exec.abortedCount.Load(); got != 0 {
		t.Fatalf("AbortWorkerRuntime called %d times before execution exited", got)
	}

	close(exec.release)
	poller.inflight.Wait()

	after, ok := q.reads.Get(id)
	if !ok || after.Status != api.WorkerStatusCanceled {
		t.Fatalf("worker after late exit = %+v, want canceled", after)
	}
	if got := exec.abortedCount.Load(); got != 1 {
		t.Fatalf("AbortWorkerRuntime calls = %d, want 1", got)
	}
	if got := outcomes.completed.Load(); got != 1 {
		t.Fatalf("canceled outcomes projected = %d, want 1", got)
	}
	if got := outcomes.delivered.Load(); got != 1 {
		t.Fatalf("outcomes delivered = %d, want 1", got)
	}

}

func TestRunStopServiceBoundsSlowWorkflowWorkerAndPollerSettlesLateExit(t *testing.T) {
	q := newTestQueue(t, 1, testdbseed.DefaultProjectID)
	testdbseed.InsertWorkflowRun(t, q.store.db, "run-slow", "parent", testdbseed.DefaultProjectID)
	q.SetWorkflowDomains(&WorkflowDomains{Runs: allowAllWorkflowRuns{}, Tasks: allowAllWorkflowRuns{}})
	exec := &slowUnwindingExecutor{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	outcomes := &recordingOutcomeRecorder{}
	poller := NewLocalWorkerPoller(q, q.reads, exec, DefaultWorkersConfig(), outcomes)
	expireRuntimeRelease(q, poller)

	id, err := q.Enqueue(t.Context(), api.WorkerTask{
		ParentSessionID: "parent",
		ProjectID:       testdbseed.DefaultProjectID,
		WorkflowRunID:   "run-slow",
		AgentType:       "implementer",
		Prompt:          "fixture",
		Brief:           "fixture",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue workflow worker", err)
	poller.claimAvailable(t.Context())
	<-exec.started

	svc := &RunStopService{Queue: q, Tasks: q.reads}
	testutil.FailErr(t, "CancelWorkersByRunID with release timeout", svc.CancelWorkersByRunID(t.Context(), "run-slow", "workflow stopped"))
	testutil.FailErr(t, "SettleWorkerCancellationsByRunID after timeout", svc.SettleWorkerCancellationsByRunID(t.Context(), "run-slow", "workflow stopped"))

	during, ok := q.reads.Get(id)
	if !ok || during.Status != api.WorkerStatusRunning || !isJobCancellationRequested(t.Context(), q, q.reads, id) {
		t.Fatalf("workflow worker during slow unwind = %+v, want running with cancellation requested", during)
	}

	close(exec.release)
	poller.inflight.Wait()

	after, ok := q.reads.Get(id)
	if !ok || after.Status != api.WorkerStatusCanceled {
		t.Fatalf("workflow worker after late exit = %+v, want canceled", after)
	}
	if got := outcomes.completed.Load(); got != 1 {
		t.Fatalf("canceled outcomes projected = %d, want 1", got)
	}
}
