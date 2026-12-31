package loopwake

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type batchResumeBarrierFixture struct {
	*queuedWaitFixture
	kickMu         sync.Mutex
	queuedInforms  []anchor.ID
	queuedSubjects []string
	resumes        atomic.Int32
	settled        atomic.Bool
	enteredOnce    sync.Once
	enteredCh      chan struct{}
	releaseCh      chan struct{}
}

func newBatchResumeBarrierFixture(t *testing.T) *batchResumeBarrierFixture {
	t.Helper()
	bf := &batchResumeBarrierFixture{
		queuedWaitFixture: newQueuedWaitFixture(t),
		enteredCh:         make(chan struct{}),
		releaseCh:         make(chan struct{}),
	}
	t.Cleanup(bf.release)
	bf.deps.ParentWorkerReading = idleParentReading
	bf.deps.QueueInform = func(_ context.Context, _ string, inform anchor.ID, env anchor.Envelope) {
		bf.kickMu.Lock()
		bf.queuedInforms = append(bf.queuedInforms, inform)
		bf.queuedSubjects = append(bf.queuedSubjects, env.Subject)
		bf.kickMu.Unlock()
	}
	return bf
}

func (bf *batchResumeBarrierFixture) signalEntered() {
	bf.enteredOnce.Do(func() { close(bf.enteredCh) })
}

func (bf *batchResumeBarrierFixture) release() {
	select {
	case <-bf.releaseCh:
	default:
		close(bf.releaseCh)
	}
}

func (bf *batchResumeBarrierFixture) armWait(t *testing.T, toolCallID, label string, cond awaitstore.Condition, triggers []WaitTrigger) {
	t.Helper()
	deadline := time.Now().Add(time.Hour)
	lease, err := bf.store.Arm(t.Context(), awaitstore.Lease{
		SessionID:  "session",
		ProjectID:  testdbseed.DefaultProjectID,
		ToolCallID: toolCallID,
		ProfileID:  "implement",
		Deadline:   deadline,
		Conditions: []awaitstore.Condition{cond},
	})
	testutil.FailErr(t, "arm wait", err)
	bf.lease = lease
	bf.loop.Waits.EnterSleep(t.Context(), "session", deadline, label, triggers, nil, SleepMoverHost, SleepHoldExplicitWait)
	bf.loop.Waits.MarkWaitCalled("session")
	if bf.loop.Waits.OnTurnComplete(t.Context(), "session", UserTurnFacts()) != UserTurnContinues {
		t.Fatal("wait settled the visible turn")
	}
}

func (bf *batchResumeBarrierFixture) armAllWorkersIdle(t *testing.T) {
	t.Helper()
	bf.armWait(t, "wait-workers", "waiting for workers",
		awaitstore.Condition{Kind: string(WaitTriggerAllWorkersIdle)},
		[]WaitTrigger{WaitTriggerTimer, WaitTriggerAllWorkersIdle})
}

func (bf *batchResumeBarrierFixture) waitEntered(t *testing.T) {
	t.Helper()
	select {
	case <-bf.enteredCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for resume barrier")
	}
}

func (bf *batchResumeBarrierFixture) drain(t *testing.T) {
	t.Helper()
	bf.release()
	bf.loop.Turns.WaitForAsyncTurns(t.Context())
	bf.loop.Nudges.DrainPending(t.Context(), "session")
	bf.loop.Turns.WaitForAsyncTurns(t.Context())
}

func (bf *batchResumeBarrierFixture) workerFinishedSubjects() []string {
	bf.kickMu.Lock()
	defer bf.kickMu.Unlock()
	var out []string
	for i, inf := range bf.queuedInforms {
		if inf == anchor.WorkerTaskFinished {
			out = append(out, bf.queuedSubjects[i])
		}
	}
	return out
}

func (bf *batchResumeBarrierFixture) allQueued() ([]anchor.ID, []string) {
	bf.kickMu.Lock()
	defer bf.kickMu.Unlock()
	return append([]anchor.ID(nil), bf.queuedInforms...), append([]string(nil), bf.queuedSubjects...)
}

func TestAllWorkersIdleBatchResumeExcludesPostAckPerWorkerKicks(t *testing.T) {
	cases := []struct {
		name  string
		order []string
	}{
		{name: "single_worker", order: []string{"job-a"}},
		{name: "two_workers_ab", order: []string{"job-a", "job-b"}},
		{name: "three_workers_abc", order: []string{"job-a", "job-b", "job-c"}},
		{name: "three_workers_cba", order: []string{"job-c", "job-b", "job-a"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bf := newBatchResumeBarrierFixture(t)
			bf.deps.HostWakeActionable = func(context.Context, HostWakeActionableInput) (api.WakeReason, error) {
				if bf.settled.Load() {
					return api.WakeReasonTurnSettled, nil
				}
				return "", nil
			}
			bf.deps.RunWaitResume = func(ctx context.Context, sessionID string, delivery WaitDelivery) (*promptresult.Result, error) {
				if err := delivery.Admitted(); err != nil {
					return nil, err
				}
				if _, stillHeld := bf.loop.Deliveries.waitWinner(sessionID); stillHeld {
					t.Errorf("waitWinner remained set after delivery.Admitted()")
				}
				close(bf.enteredCh)
				select {
				case <-bf.releaseCh:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				ctx = beginExecutorTurn(ctx, bf.loop, sessionID)
				finish := bf.loop.Admission.BeginPromptExecution(ctx, sessionID)
				bf.loop.Observations.ObservePrompt(ctx, sessionID)(inject.CoordinatorTurnFrame{
					ObservedWorkerResults: settledBatchResults(tc.order...), BatchWakeCount: len(tc.order),
				})
				bf.resumes.Add(1)
				bf.settled.Store(true)
				finish()
				return &promptresult.Result{}, nil
			}
			bf.loop.SetDeps(bf.deps)
			bf.armAllWorkersIdle(t)

			bf.loop.Nudges.NudgeAfterWorkerJobTerminal(
				t.Context(), "session", tc.order[0],
				anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{WorkerAttempt: 1},
			)
			bf.waitEntered(t)

			for _, jobID := range tc.order {
				bf.loop.Nudges.NudgeAfterWorkerJobTerminal(
					t.Context(), "session", jobID,
					anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{WorkerAttempt: 1},
				)
			}
			if trail := bf.loop.Outcomes.Trails()["session"]; len(trail.Defects) != 0 {
				t.Fatalf("defects while batch wakes held: %+v", trail.Defects)
			}

			bf.drain(t)
			if bf.resumes.Load() != 1 || bf.prompts.Load() != 0 {
				t.Fatalf("expected 1 admitted resume and 0 extra prompts, got resumes=%d prompts=%d",
					bf.resumes.Load(), bf.prompts.Load())
			}
			if got := bf.workerFinishedSubjects(); len(got) != 0 {
				t.Fatalf("expected 0 leaked WorkerTaskFinished kicks for observed batch IDs, got %v", got)
			}
			if trail := bf.loop.Outcomes.Trails()["session"]; len(trail.Defects) != 0 {
				t.Fatalf("defects after observation: %+v", trail.Defects)
			}
		})
	}
}

func (bf *batchResumeBarrierFixture) admitAndHold(observeBeforeHold, observeAfterHold bool, observedIDs []string, returnErr error) {
	bf.deps.RunWaitResume = func(ctx context.Context, sessionID string, delivery WaitDelivery) (*promptresult.Result, error) {
		if err := delivery.Admitted(); err != nil {
			return nil, err
		}
		ctx = beginExecutorTurn(ctx, bf.loop, sessionID)
		if observeBeforeHold {
			finish := bf.loop.Admission.BeginPromptExecution(ctx, sessionID)
			defer finish()
			bf.loop.Observations.ObservePrompt(ctx, sessionID)(inject.CoordinatorTurnFrame{
				ObservedWorkerResults: settledBatchResults(observedIDs...), BatchWakeCount: len(observedIDs),
			})
			bf.signalEntered()
			select {
			case <-bf.releaseCh:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return &promptresult.Result{}, returnErr
		}
		bf.signalEntered()
		select {
		case <-bf.releaseCh:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if returnErr != nil {
			return nil, returnErr
		}
		finish := bf.loop.Admission.BeginPromptExecution(ctx, sessionID)
		if observeAfterHold {
			bf.loop.Observations.ObservePrompt(ctx, sessionID)(inject.CoordinatorTurnFrame{
				ObservedWorkerResults: settledBatchResults(observedIDs...), BatchWakeCount: len(observedIDs),
			})
		}
		finish()
		return &promptresult.Result{}, nil
	}
	bf.loop.SetDeps(bf.deps)
}

func TestAllWorkersIdleBatchResumeObservationControls(t *testing.T) {
	t.Run("mixed_visible_and_omitted_batch_recovers_omitted_once", func(t *testing.T) {
		bf := newBatchResumeBarrierFixture(t)
		records := bf.loop.Outcomes.For("session")
		bf.deps.RunPrompt = func(ctx context.Context, in HostWakeActionableInput) (*promptresult.Result, error) {
			bf.prompts.Add(1)
			ctx, outcome := actionoutcome.BeginTurn(ctx, records.Turns, in.SessionID, "recovery-omitted")
			actionoutcome.Dispatch(ctx)
			outcome.Finish(nil, nil, "")
			return &promptresult.Result{}, nil
		}
		bf.admitAndHold(false, true, []string{"job-visible"}, nil)
		bf.armAllWorkersIdle(t)

		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), "session", "job-visible",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{WorkerAttempt: 1})
		bf.waitEntered(t)

		visCtx, visAct := actionoutcome.Capture(t.Context(), api.ContinuationActionFeedback)
		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(visCtx, "session", "job-visible",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{WorkerAttempt: 1})
		visAct.Commit(records, "session", nil)

		omitCtx, omitAct := actionoutcome.Capture(t.Context(), api.ContinuationActionFeedback)
		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(omitCtx, "session", "job-omitted",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{WorkerAttempt: 1})
		omitAct.Commit(records, "session", nil)

		bf.drain(t)
		if got := bf.workerFinishedSubjects(); len(got) != 1 || got[0] != "job-omitted" {
			t.Fatalf("expected only omitted job-omitted recovered once with 0 duplicate for job-visible, got %v", got)
		}
		if bf.prompts.Load() != 1 {
			t.Fatalf("expected exactly 1 recovery prompt for omitted sibling, got %d", bf.prompts.Load())
		}
		trail := bf.loop.Outcomes.Trails()["session"]
		if len(trail.Defects) != 0 {
			t.Fatalf("unexpected defects: %+v", trail.Defects)
		}
		var sawRoutedVisible, sawDeliveredOmitted bool
		for _, w := range trail.Wakes {
			if w.State == api.WakeStateRoutedToWait && w.LeaseID == bf.lease.ID {
				sawRoutedVisible = true
			}
			if w.State == api.WakeStateDelivered && w.TurnID == "recovery-omitted" {
				sawDeliveredOmitted = true
			}
		}
		if !sawRoutedVisible || !sawDeliveredOmitted {
			t.Fatalf("expected routed visible and delivered omitted wakes, got %+v", trail.Wakes)
		}
	})

	t.Run("successful_return_without_observation_recovers_retained_siblings", func(t *testing.T) {
		bf := newBatchResumeBarrierFixture(t)
		records := bf.loop.Outcomes.For("session")
		bf.deps.RunPrompt = func(ctx context.Context, in HostWakeActionableInput) (*promptresult.Result, error) {
			bf.prompts.Add(1)
			ctx, outcome := actionoutcome.BeginTurn(ctx, records.Turns, in.SessionID, "recovery-unobserved")
			actionoutcome.Dispatch(ctx)
			outcome.Finish(nil, nil, "")
			return &promptresult.Result{}, nil
		}
		bf.admitAndHold(false, false, nil, nil)
		bf.armAllWorkersIdle(t)

		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), "session", "job-a",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{WorkerAttempt: 1})
		bf.waitEntered(t)

		sibCtx, sibAct := actionoutcome.Capture(t.Context(), api.ContinuationActionFeedback)
		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(sibCtx, "session", "job-b",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{WorkerAttempt: 1})
		sibAct.Commit(records, "session", nil)

		bf.drain(t)
		if got := bf.workerFinishedSubjects(); len(got) != 1 || got[0] != "job-b" {
			t.Fatalf("expected unobserved success to recover job-b kick, got %v", got)
		}
		trail := bf.loop.Outcomes.Trails()["session"]
		if len(trail.Defects) != 0 {
			t.Fatalf("unexpected defects: %+v", trail.Defects)
		}
		if len(trail.Continuations) != 1 || trail.Continuations[0].TurnID != "recovery-unobserved" {
			t.Fatalf("expected live continuation on recovery-unobserved, got %+v", trail.Continuations)
		}
	})

	t.Run("empty_id_decision_and_scan_preserved", func(t *testing.T) {
		bf := newBatchResumeBarrierFixture(t)
		bf.admitAndHold(false, true, []string{"job-covered"}, nil)
		bf.armAllWorkersIdle(t)

		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), "session", "job-covered",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{WorkerAttempt: 1})
		bf.waitEntered(t)

		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), "session", "",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "leg-unknown", anchor.Envelope{})
		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), "session", "job-covered",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{WorkerDecisionRequest: map[string]any{"question": "proceed?"}})
		bf.loop.Nudges.NudgeScanFinished(t.Context(), "session", "scan-1", anchor.Envelope{})

		bf.drain(t)
		informs, subjects := bf.allQueued()
		var gotUnknown, gotDecision, gotScan bool
		for i, inf := range informs {
			switch {
			case inf == anchor.WorkerTaskFinished && subjects[i] == "leg-unknown":
				gotUnknown = true
			case inf == anchor.WorkerTaskFinished && subjects[i] == "job-covered":
				gotDecision = true
			case inf == anchor.ScanFinished:
				gotScan = true
			}
		}
		if !gotUnknown || !gotDecision || !gotScan {
			t.Fatalf("expected unknown=%v decision=%v scan=%v; informs=%v subjects=%v",
				gotUnknown, gotDecision, gotScan, informs, subjects)
		}
	})
}

func TestAllWorkersIdleBatchResumeScopeControls(t *testing.T) {
	t.Run("result_after_presentation_snapshot_not_suppressed", func(t *testing.T) {
		bf := newBatchResumeBarrierFixture(t)
		bf.admitAndHold(true, false, []string{"job-a", "job-post-snapshot"}, nil)
		bf.armAllWorkersIdle(t)

		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), "session", "job-a",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{WorkerAttempt: 1})
		bf.waitEntered(t)
		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), "session", "job-post-snapshot",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{WorkerAttempt: 1})

		bf.drain(t)
		if got := bf.workerFinishedSubjects(); len(got) != 1 || got[0] != "job-post-snapshot" {
			t.Fatalf("expected post-presentation completion to remain deliverable, got %v", got)
		}
	})

	t.Run("next_worker_done_does_not_suppress_sibling_completion", func(t *testing.T) {
		bf := newBatchResumeBarrierFixture(t)
		bf.admitAndHold(false, true, []string{"job-a", "job-b"}, nil)
		bf.armWait(t, "wait-next", "waiting for job-a",
			awaitstore.Condition{Kind: string(WaitTriggerNextWorkerDone), Handles: []string{"job-a"}},
			[]WaitTrigger{WaitTriggerTimer, WaitTriggerNextWorkerDone})

		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), "session", "job-a",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{WorkerAttempt: 1})
		bf.waitEntered(t)
		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), "session", "job-b",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{WorkerAttempt: 1})

		bf.drain(t)
		if got := bf.workerFinishedSubjects(); len(got) != 1 || got[0] != "job-b" {
			t.Fatalf("expected next_worker_done to preserve sibling job-b kick, got %v", got)
		}
	})
}

func settledBatchResults(ids ...string) []api.WorkerResultRef {
	var results []api.WorkerResultRef
	for _, id := range ids {
		results = append(results, api.WorkerResultRef{JobID: id, ResultID: "result-" + id, Attempt: 1})
	}
	return results
}
