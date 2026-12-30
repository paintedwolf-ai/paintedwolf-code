package worker

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type flakyTaskReadStore struct {
	queue     *SQLQueue
	failReads atomic.Int32
	readErr   error
}

func (s *flakyTaskReadStore) Get(jobID string) (*api.WorkerTask, bool) {
	return s.queue.reads.Get(jobID)
}

func (s *flakyTaskReadStore) ReadTask(ctx context.Context, jobID string) (*api.WorkerTask, bool, error) {
	if s.failReads.Add(-1) >= 0 {
		return nil, false, s.readErr
	}
	return s.queue.reads.ReadTask(ctx, jobID)
}

type recordingSummaryProjection struct {
	workeroutcomes.SummaryProjection
	cards atomic.Int32
}

func (p *recordingSummaryProjection) Append(_ context.Context, _ string, in workeroutcomes.SummaryInput) (string, error) {
	p.cards.Add(1)
	return in.Status, nil
}

type recordingCancellationProjection struct {
	cards *atomic.Int32
}

func (p *recordingCancellationProjection) Append(context.Context, string, workeroutcomes.CancellationInput) error {
	p.cards.Add(1)
	return nil
}

type outcomeDeliveryProbe struct {
	results  *workeroutcomes.Results
	proofs   atomic.Int32
	wakes    atomic.Int32
	terminal atomic.Int32
}

func (p *outcomeDeliveryProbe) ReadTask(ctx context.Context, jobID string) (workeroutcomes.SummaryInput, bool, error) {
	return p.results.ReadTask(ctx, jobID)
}

func (p *outcomeDeliveryProbe) ProjectResult(ctx context.Context, in workeroutcomes.SummaryInput, result api.WorkerResult) (string, error) {
	return p.results.ProjectResult(ctx, in, result)
}

func (p *outcomeDeliveryProbe) ProjectFailure(ctx context.Context, in workeroutcomes.SummaryInput, err error) error {
	return p.results.ProjectFailure(ctx, in, err)
}

func (p *outcomeDeliveryProbe) RecordTerminalProof(context.Context, string, string, string) error {
	p.proofs.Add(1)
	return nil
}

func (p *outcomeDeliveryProbe) Terminal(context.Context, string, string) {
	p.terminal.Add(1)
}

func (p *outcomeDeliveryProbe) NudgeLegFinished(context.Context, string, time.Time, string) {}

func (p *outcomeDeliveryProbe) ShouldNudge(context.Context, string, string, string) bool {
	return true
}

func (p *outcomeDeliveryProbe) AfterTerminal(context.Context, string, string, anchor.Envelope) {
	p.wakes.Add(1)
}

func (p *outcomeDeliveryProbe) EnvelopeForTerminal(context.Context, string, string) anchor.Envelope {
	return anchor.Envelope{}
}

func (p *outcomeDeliveryProbe) Arm(context.Context, string, string) {}

func seedTerminalWorkerTask(t *testing.T, q *SQLQueue, status api.WorkerStatus) api.WorkerTask {
	t.Helper()
	ctx := t.Context()
	id, err := q.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
		Prompt:          "check outcome delivery",
		Brief:           "fixture",
		ParentSessionID: "parent-1",
		AgentType:       "implementer",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue worker task", err)
	claimed, err := q.ClaimNext(ctx, ClaimRequest{
		ProjectID:       testdbseed.DefaultProjectID,
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "claim worker task", err)
	switch status {
	case api.WorkerStatusComplete:
		won, completeErr := q.Complete(ctx, claimed, api.WorkerResult{
			Status:   string(api.WorkerSummaryStatusComplete),
			Response: "done",
		})
		if completeErr != nil || !won {
			t.Fatalf("complete won=%v err=%v", won, completeErr)
		}
	case api.WorkerStatusFailed:
		won, failErr := q.Fail(ctx, claimed, errors.New("worker execution failed"))
		if failErr != nil || !won {
			t.Fatalf("fail won=%v err=%v", won, failErr)
		}
	case api.WorkerStatusCanceled:
		if cancelErr := q.Cancel(ctx, id, &api.WorkerResult{
			Status:   string(api.WorkerSummaryStatusCanceled),
			Response: "stopped by operator",
		}); cancelErr != nil {
			t.Fatalf("cancel err=%v", cancelErr)
		}
	default:
		t.Fatalf("unsupported status %q", status)
	}
	pending, err := q.reads.ListPendingOutcomes(ctx)
	testutil.FailErr(t, "list pending outcomes", err)
	for _, task := range pending {
		if task.ID == id {
			return task
		}
	}
	t.Fatalf("seeded task %s not found in pending outcomes", id)
	return api.WorkerTask{}
}

func TestDeliverOutcomeRetriesTransientTaskReadErrorOnce(t *testing.T) {
	for _, status := range []api.WorkerStatus{
		api.WorkerStatusComplete,
		api.WorkerStatusFailed,
		api.WorkerStatusCanceled,
	} {
		t.Run(string(status), func(t *testing.T) {
			ctx := t.Context()
			q := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent-1")
			task := seedTerminalWorkerTask(t, q, status)

			readErr := errors.New("transient sqlite busy")
			flaky := &flakyTaskReadStore{queue: q, readErr: readErr}
			flaky.failReads.Store(1)

			summaries := &recordingSummaryProjection{}
			cancellations := &recordingCancellationProjection{cards: &summaries.cards}
			results := workeroutcomes.NewResults(workeroutcomes.ResultPorts{
				Tasks:         flaky,
				Summaries:     summaries,
				Cancellations: cancellations,
			})
			probe := &outcomeDeliveryProbe{results: results}
			bridge := &SessionOutcomeBridge{
				Workers: probe,
				Loop:    probe,
				Results: probe,
				State:   probe,
				Closure: probe,
			}
			poller := &LocalWorkerPoller{Queue: q, Tasks: q.reads, Outcomes: bridge}

			// First attempt fails on task read: no card, no proof, no wake, outcome stays pending.
			err := poller.deliverOutcome(ctx, task)
			if !errors.Is(err, readErr) {
				t.Fatalf("first deliverOutcome err = %v, want %v", err, readErr)
			}
			if summaries.cards.Load() != 0 || probe.proofs.Load() != 0 || probe.wakes.Load() != 0 {
				t.Fatalf("failed read produced side effects: cards=%d proofs=%d wakes=%d",
					summaries.cards.Load(), probe.proofs.Load(), probe.wakes.Load())
			}
			pending, err := q.reads.ListPendingOutcomes(ctx)
			testutil.FailErr(t, "list pending after failed read", err)
			if len(pending) != 1 || pending[0].ID != task.ID {
				t.Fatalf("pending outcomes after failed read = %+v, want [%s]", pending, task.ID)
			}

			// Second attempt succeeds: one card, one proof, expected wake count, and outcome acknowledged.
			if err := poller.deliverOutcome(ctx, task); err != nil {
				t.Fatalf("second deliverOutcome err = %v", err)
			}
			wantWakes := int32(1)
			if status == api.WorkerStatusCanceled {
				wantWakes = 0
			}
			if summaries.cards.Load() != 1 || probe.proofs.Load() != 1 || probe.wakes.Load() != wantWakes {
				t.Fatalf("after recovery got cards=%d proofs=%d wakes=%d, want 1/1/%d",
					summaries.cards.Load(), probe.proofs.Load(), probe.wakes.Load(), wantWakes)
			}
			pending, err = q.reads.ListPendingOutcomes(ctx)
			testutil.FailErr(t, "list pending after recovery", err)
			if len(pending) != 0 {
				t.Fatalf("pending outcomes after recovery = %+v, want empty", pending)
			}
		})
	}
}

func TestDeliverOutcomeAbsentJobPreservesExistingBehavior(t *testing.T) {
	for _, status := range []api.WorkerStatus{
		api.WorkerStatusComplete,
		api.WorkerStatusFailed,
		api.WorkerStatusCanceled,
	} {
		t.Run(string(status), func(t *testing.T) {
			ctx := t.Context()
			q := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent-1")
			const absentJobID = "job-does-not-exist"

			summaries := &recordingSummaryProjection{}
			cancellations := &recordingCancellationProjection{cards: &summaries.cards}
			results := workeroutcomes.NewResults(workeroutcomes.ResultPorts{
				Tasks:         q.reads,
				Summaries:     summaries,
				Cancellations: cancellations,
			})
			probe := &outcomeDeliveryProbe{results: results}
			bridge := &SessionOutcomeBridge{
				Workers: probe,
				Loop:    probe,
				Results: probe,
				State:   probe,
				Closure: probe,
			}

			var err error
			switch status {
			case api.WorkerStatusComplete:
				err = bridge.OnWorkerComplete(ctx, absentJobID, api.WorkerResult{
					Status:   string(api.WorkerSummaryStatusComplete),
					Response: "done",
				})
			case api.WorkerStatusFailed:
				err = bridge.OnWorkerFailed(ctx, absentJobID, errors.New("worker execution failed"))
			case api.WorkerStatusCanceled:
				err = bridge.OnWorkerComplete(ctx, absentJobID, api.WorkerResult{
					Status:   string(api.WorkerSummaryStatusCanceled),
					Response: "canceled",
				})
			}
			if err != nil {
				t.Fatalf("absent job bridge delivery err = %v, want nil", err)
			}
			if summaries.cards.Load() != 0 || probe.proofs.Load() != 0 || probe.wakes.Load() != 0 {
				t.Fatalf("absent job produced side effects: cards=%d proofs=%d wakes=%d",
					summaries.cards.Load(), probe.proofs.Load(), probe.wakes.Load())
			}
		})
	}
}
