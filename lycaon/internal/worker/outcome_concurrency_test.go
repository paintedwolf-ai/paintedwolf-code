package worker

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type cycleOutcomeRecorder struct {
	discardOutcomeRecorder
	queue WorkerQueue
	ready atomic.Int32
}

func (r *cycleOutcomeRecorder) OnWorkerComplete(ctx context.Context, jobID string, _ api.WorkerResult) error {
	// Yield so peer deliveries contend while this projection is in flight.
	runtime.Gosched()
	idle, err := workeroutcomes.ParentSessionWorkerCycleIdle(ctx, r.queue, testdbseed.DefaultProjectID, "parent", jobID)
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
		id, err := queue.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{Prompt: "fixture", Brief: "fixture", ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal})
		testutil.FailErr(t, "enqueue worker", err)
		claimed, err := queue.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal})
		testutil.FailErr(t, "claim worker", err)
		won, err := queue.Complete(ctx, claimed, api.WorkerResult{Status: "complete"})
		testutil.FailErr(t, "complete worker", err)
		if !won {
			t.Fatal("lost worker claim")
		}
		task, _ := queue.Get(id)
		tasks = append(tasks, *task)
	}
	recorder := &cycleOutcomeRecorder{queue: queue}
	poller := NewLocalWorkerPoller(queue, panicExecutor{}, DefaultWorkersConfig(), recorder)
	var group sync.WaitGroup
	failures := make(chan error, len(tasks))
	start := make(chan struct{})
	for _, task := range tasks {
		group.Go(func() { <-start; failures <- poller.deliverOutcome(ctx, task) })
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
	pending, err := queue.ListPendingOutcomes(ctx)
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
		Prompt: "fixture", Brief: "fixture", ParentSessionID: "parent",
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
	task, ok := queue.Get(id)
	if !ok {
		t.Fatal("completed task missing")
	}

	recorder := &countingOutcomeRecorder{}
	poller := NewLocalWorkerPoller(queue, panicExecutor{}, DefaultWorkersConfig(), recorder)
	var group sync.WaitGroup
	errs := make(chan error, 2)
	start := make(chan struct{})
	for range 2 {
		group.Go(func() { <-start; errs <- poller.deliverOutcome(ctx, *task) })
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
