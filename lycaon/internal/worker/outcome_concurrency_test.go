package worker

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type cycleOutcomeRecorder struct {
	discardOutcomeRecorder
	tasks workeroutcomes.CycleLedger
	ready atomic.Int32
}

func (r *cycleOutcomeRecorder) OnWorkerComplete(ctx context.Context, jobID string, _ api.WorkerResult) error {
	// Yield so peer deliveries contend while this projection is in flight.
	runtime.Gosched()
	idle, err := workeroutcomes.ParentSessionWorkerCycleIdle(ctx, r.tasks, testdbseed.DefaultProjectID, "parent", jobID)
	if idle {
		r.ready.Add(1)
	}
	return err
}

func TestConcurrentOutcomesSettleParentCycle(t *testing.T) {
	ctx := t.Context()
	queue := newTestQueue(t, 32, testdbseed.DefaultProjectID, "parent")
	var tasks []api.WorkerTask
	for range 16 {
		id, err := queue.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{AgentType: "implementer", Prompt: "fixture", Brief: "fixture", ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal})
		testutil.FailErr(t, "enqueue worker", err)
		claimed, err := queue.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal})
		testutil.FailErr(t, "claim worker", err)
		won, err := queue.Complete(ctx, claimed, api.WorkerResult{Status: "complete"})
		testutil.FailErr(t, "complete worker", err)
		if !won {
			t.Fatal("lost worker claim")
		}
		task, _ := queue.reads.Get(id)
		tasks = append(tasks, *task)
	}
	recorder := &cycleOutcomeRecorder{tasks: queue.reads}
	poller := NewLocalWorkerPoller(queue, queue.reads, panicExecutor{}, DefaultWorkersConfig(), recorder)
	var group sync.WaitGroup
	failures := make(chan error, len(tasks))
	start := make(chan struct{})
	for _, task := range tasks {
		group.Go(func() { <-start; failures <- poller.Outcomes.deliver(ctx, task) })
	}
	close(start)
	group.Wait()
	close(failures)
	for err := range failures {
		testutil.FailErr(t, "deliver worker outcome", err)
	}
	if got := recorder.ready.Load(); got != 1 {
		t.Fatalf("ready cycles=%d, want exactly one", got)
	}
	pending, err := queue.reads.ListPendingOutcomes(ctx)
	testutil.FailErr(t, "read pending outcomes", err)
	if len(pending) != 0 {
		t.Fatal("terminal results remain unacknowledged")
	}
}

type countingOutcomeRecorder struct {
	discardOutcomeRecorder
	completes atomic.Int32
	delivered atomic.Int32
}

func (r *countingOutcomeRecorder) OnWorkerComplete(context.Context, string, api.WorkerResult) error {
	runtime.Gosched()
	r.completes.Add(1)
	return nil
}

func (r *countingOutcomeRecorder) OnOutcomeDelivered(context.Context, api.WorkerTask) {
	r.delivered.Add(1)
}

// Invariant I32 (D61): concurrent deliveries of the same committed outcome
// (executor publish + recovery tick) both succeed, and only the first projects
// and releases the runtime.
func TestDeliverOutcomeConcurrentDuplicateDeliversOnce(t *testing.T) {
	ctx := t.Context()
	queue := newTestQueue(t, 4, testdbseed.DefaultProjectID, "parent")
	id, err := queue.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
		Prompt: "fixture", Brief: "fixture", ParentSessionID: "parent", AgentType: "implementer",
		ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue worker", err)
	claimed, err := queue.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim worker", err)
	won, err := queue.Complete(ctx, claimed, api.WorkerResult{Status: "complete"})
	testutil.FailErr(t, "complete worker", err)
	if !won {
		t.Fatal("lost worker claim")
	}
	task, ok := queue.reads.Get(id)
	if !ok {
		t.Fatal("completed task missing")
	}

	recorder := &countingOutcomeRecorder{}
	poller := NewLocalWorkerPoller(queue, queue.reads, panicExecutor{}, DefaultWorkersConfig(), recorder)
	var group sync.WaitGroup
	errs := make(chan error, 2)
	start := make(chan struct{})
	for range 2 {
		group.Go(func() { <-start; errs <- poller.Outcomes.deliver(ctx, *task) })
	}
	close(start)
	group.Wait()
	close(errs)
	for err := range errs {
		testutil.FailErr(t, "deliver duplicate outcome", err)
	}
	if got := recorder.completes.Load(); got != 1 {
		t.Fatalf("OnWorkerComplete calls = %d, want 1", got)
	}
	if got := recorder.delivered.Load(); got != 1 {
		t.Fatalf("OnOutcomeDelivered calls = %d, want 1", got)
	}
}

type stubFailureRenderer struct{}

func (stubFailureRenderer) RenderExecuteFailure(err error) api.WorkerFailure {
	var claimRefusal *ClaimRefusalError
	if errors.As(err, &claimRefusal) && claimRefusal.Refusal != "" {
		return api.WorkerFailure{
			Code:    ExecuteFailureCode(err),
			Message: "This round did not start because blueprint approval was withdrawn.",
		}
	}
	return api.WorkerFailure{
		Code:    ExecuteFailureCode(err),
		Message: "This round stopped before returning a report to the coordinator.",
	}
}

type recordingFailureOutcome struct {
	discardOutcomeRecorder
	failedErr error
}

func (r *recordingFailureOutcome) OnWorkerFailed(_ context.Context, _ string, err error) error {
	r.failedErr = err
	return nil
}

// Decision 067 fault 1: deliverOutcome preserves the provider failure reason on
// ordinary failures while delivering the pack refusal copy on a refused claim.
func TestDeliverOutcomePreservesProviderErrorAndUsesPackCopyForClaimRefusal(t *testing.T) {
	ctx := t.Context()

	t.Run("provider_failure_keeps_reason", func(t *testing.T) {
		queue := newTestQueue(t, 4, testdbseed.DefaultProjectID, "parent")
		queue.store.failureCatalog = stubFailureRenderer{}
		id, err := queue.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
			Prompt: "fixture", Brief: "fixture", ParentSessionID: "parent", AgentType: "implementer",
			ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal,
		})
		testutil.FailErr(t, "enqueue", err)
		claimed, err := queue.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal})
		testutil.FailErr(t, "claim", err)
		won, err := queue.Fail(ctx, claimed, &failure.ProviderServerError{ProviderID: "anthropic", Status: 503})
		testutil.FailErr(t, "fail", err)
		if !won {
			t.Fatal("fail lost claim")
		}
		task, ok := queue.reads.Get(id)
		if !ok {
			t.Fatal("failed task missing")
		}
		rec := &recordingFailureOutcome{}
		poller := NewLocalWorkerPoller(queue, queue.reads, panicExecutor{}, DefaultWorkersConfig(), rec)
		testutil.FailErr(t, "deliver outcome", poller.Outcomes.deliver(ctx, *task))
		if rec.failedErr == nil || rec.failedErr.Error() != "Provider gateway returned HTTP 503." {
			t.Fatalf("coordinator received %v, want %q", rec.failedErr, "Provider gateway returned HTTP 503.")
		}
	})

	t.Run("claim_refusal_uses_pack_copy", func(t *testing.T) {
		queue := newTestQueue(t, 4, testdbseed.DefaultProjectID, "parent")
		queue.store.failureCatalog = stubFailureRenderer{}
		id, err := queue.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
			Prompt: "fixture", Brief: "fixture", ParentSessionID: "parent", AgentType: "implementer",
			ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal,
		})
		testutil.FailErr(t, "enqueue", err)
		claimed, err := queue.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal})
		testutil.FailErr(t, "claim", err)
		won, err := queue.Fail(ctx, claimed, &ClaimRefusalError{Refusal: api.WorkerRoundNextRefusedApprovalWithdrawn})
		testutil.FailErr(t, "fail", err)
		if !won {
			t.Fatal("fail lost claim")
		}
		task, ok := queue.reads.Get(id)
		if !ok {
			t.Fatal("failed task missing")
		}
		rec := &recordingFailureOutcome{}
		poller := NewLocalWorkerPoller(queue, queue.reads, panicExecutor{}, DefaultWorkersConfig(), rec)
		testutil.FailErr(t, "deliver outcome", poller.Outcomes.deliver(ctx, *task))
		want := "This round did not start because blueprint approval was withdrawn."
		if rec.failedErr == nil || rec.failedErr.Error() != want {
			t.Fatalf("coordinator received %v, want %q", rec.failedErr, want)
		}
		if strings.Contains(rec.failedErr.Error(), "continuation round refused at claim") {
			t.Fatalf("leaked Go error string: %q", rec.failedErr.Error())
		}
	})
}
