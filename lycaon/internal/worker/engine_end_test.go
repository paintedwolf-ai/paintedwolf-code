package worker

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// endingExecutor works until its context ends and then returns what end says.
type endingExecutor struct {
	started chan struct{}
	end     func(error) (api.WorkerResult, error)
}

func (e *endingExecutor) Execute(ctx context.Context, _ api.WorkerTask, _ WorkerRunContext) (api.WorkerResult, error) {
	e.started <- struct{}{}
	<-ctx.Done()
	return e.end(ctx.Err())
}

func (*endingExecutor) AbortWorkerRuntime(context.Context, api.WorkerTask) error { return nil }

func enqueueEngineEndWorker(t *testing.T, queue *SQLQueue) string {
	t.Helper()
	id, err := queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
		Prompt: "fixture", Brief: "fixture", AgentType: "implementer", ParentSessionID: "parent",
		ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue worker", err)
	return id
}

// endEngineWhileWorking runs one engine until its worker is at work, and ends it.
func endEngineWhileWorking(t *testing.T, queue *SQLQueue, end func(error) (api.WorkerResult, error), before func()) {
	t.Helper()
	executor := &endingExecutor{started: make(chan struct{}, 1), end: end}
	poller := NewLocalWorkerPoller(queue, executor, DefaultWorkersConfig(), discardOutcomeRecorder{})
	ctx, stop := context.WithCancelCause(t.Context())
	defer stop(nil)
	poller.claimAvailable(ctx)
	testutil.AwaitClosed(t, "the worker starts", receivedOnce(executor.started))
	before()
	stop(lifecycle.ErrEngineEnding)
	poller.inflight.Wait()
}

func receivedOnce(signal <-chan struct{}) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		<-signal
		close(done)
	}()
	return done
}

// The end of the engine is nobody's stop: only what the round had reached, or
// what a person had asked for before, decides what becomes of its job.
func TestTheEndOfTheEngineDecidesNothingAboutAWorker(t *testing.T) {
	interrupted := func(cause error) (api.WorkerResult, error) { return api.WorkerResult{}, cause }
	for name, tc := range map[string]struct {
		end     func(error) (api.WorkerResult, error)
		stopped bool
		want    api.WorkerStatus
		attempt db.WorkerAttemptStatus
	}{
		"in its turn": {end: interrupted, want: api.WorkerStatusPending, attempt: db.WorkerAttemptStatusInterrupted},
		"with an error of what the end took away": {
			end:  func(error) (api.WorkerResult, error) { return api.WorkerResult{}, errors.New("connection closed") },
			want: api.WorkerStatusPending, attempt: db.WorkerAttemptStatusInterrupted,
		},
		"with its result": {
			end:  func(error) (api.WorkerResult, error) { return api.WorkerResult{Status: "complete"}, nil },
			want: api.WorkerStatusComplete, attempt: db.WorkerAttemptStatusSucceeded,
		},
		"as it begins to wait": {
			end: func(error) (api.WorkerResult, error) {
				return api.WorkerResult{Status: string(api.WorkerStatusWaiting)}, nil
			},
			want: api.WorkerStatusWaiting, attempt: db.WorkerAttemptStatusSuspended,
		},
		"stopped before": {end: interrupted, stopped: true, want: api.WorkerStatusCanceled, attempt: db.WorkerAttemptStatusCanceled},
	} {
		t.Run(name, func(t *testing.T) {
			queue := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent")
			id := enqueueEngineEndWorker(t, queue)
			endEngineWhileWorking(t, queue, tc.end, func() {
				if tc.stopped {
					_, err := queue.RequestCancellation(t.Context(), id)
					testutil.FailErr(t, "stop the worker", err)
				}
			})
			job, ok := queue.Get(id)
			if !ok || job.Status != tc.want {
				t.Fatalf("job = %+v, want %s", job, tc.want)
			}
			var attempt string
			testutil.FailErr(t, "read attempt", queue.db.QueryRowContext(t.Context(),
				`SELECT status FROM worker_attempts WHERE worker_job_id = ?`, id).Scan(&attempt))
			if attempt != string(tc.attempt) {
				t.Fatalf("attempt ended as %s, want %s", attempt, tc.attempt)
			}
		})
	}
}

func TestEndingTheEngineNeverSpendsAnAttempt(t *testing.T) {
	queue := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent")
	id := enqueueEngineEndWorker(t, queue)
	for range maxWorkerExecutionAttempts + 2 {
		endEngineWhileWorking(t, queue, func(cause error) (api.WorkerResult, error) { return api.WorkerResult{}, cause }, func() {})
		if job, ok := queue.Get(id); !ok || job.Status != api.WorkerStatusPending {
			t.Fatalf("job = %+v, want it pending for the next engine", job)
		}
	}
	spent, _, err := queue.AttemptsSpent(t.Context(), id)
	testutil.FailErr(t, "count attempts", err)
	if spent != 0 {
		t.Fatalf("%d attempts spent by ending the engine", spent)
	}
	claimed, err := queue.ClaimNext(t.Context(), ClaimRequest{ClaimedBy: "next engine", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim by the next engine", err)
	if won, err := queue.Complete(t.Context(), claimed, api.WorkerResult{Status: "complete"}); err != nil || !won {
		t.Fatalf("complete by the next engine: won %v, %v", won, err)
	}
}
