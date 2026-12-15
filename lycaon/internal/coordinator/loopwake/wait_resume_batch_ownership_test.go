package loopwake

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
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
	bf.deps.WorkerCycleIdle = func(context.Context, *api.Session, string) (bool, error) { return true, nil }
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
	bf.loop.Waits.EnterSleep(t.Context(), "session", deadline, label, triggers, nil, SleepMoverHost)
	bf.loop.Waits.MarkWaitCalled("session")
	if bf.loop.Waits.OnTurnComplete(t.Context(), "session", false) != UserTurnContinues {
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
			bf.deps.HostWakeActionable = func(context.Context, HostWakeActionableInput) api.WakeReason {
				if bf.settled.Load() {
					return api.WakeReasonTurnSettled
				}
				return ""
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
				finish := bf.loop.Admission.BeginPromptExecution(ctx, sessionID)
				bf.loop.Observations.ObservePrompt(ctx, sessionID)(inject.CoordinatorTurnFrame{
					ObservedWorkerJobIDs: append([]string(nil), tc.order...),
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
				anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{},
			)
			bf.waitEntered(t)

			for _, jobID := range tc.order {
				bf.loop.Nudges.NudgeAfterWorkerJobTerminal(
					t.Context(), "session", jobID,
					anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{},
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
		if observeBeforeHold {
			finish := bf.loop.Admission.BeginPromptExecution(ctx, sessionID)
			defer finish()
			bf.loop.Observations.ObservePrompt(ctx, sessionID)(inject.CoordinatorTurnFrame{
				ObservedWorkerJobIDs: append([]string(nil), observedIDs...),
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
				ObservedWorkerJobIDs: append([]string(nil), observedIDs...),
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
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
		bf.waitEntered(t)

		visCtx, visAct := actionoutcome.Capture(t.Context(), api.ContinuationActionFeedback)
		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(visCtx, "session", "job-visible",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
		visAct.Commit(records, "session", nil)

		omitCtx, omitAct := actionoutcome.Capture(t.Context(), api.ContinuationActionFeedback)
		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(omitCtx, "session", "job-omitted",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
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
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
		bf.waitEntered(t)

		sibCtx, sibAct := actionoutcome.Capture(t.Context(), api.ContinuationActionFeedback)
		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(sibCtx, "session", "job-b",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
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
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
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
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
		bf.waitEntered(t)
		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), "session", "job-post-snapshot",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})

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
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
		bf.waitEntered(t)
		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), "session", "job-b",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})

		bf.drain(t)
		if got := bf.workerFinishedSubjects(); len(got) != 1 || got[0] != "job-b" {
			t.Fatalf("expected next_worker_done to preserve sibling job-b kick, got %v", got)
		}
	})
}

func TestAllWorkersIdleBatchResumeAdmissionRetryControls(t *testing.T) {
	t.Run("failed_admission_never_activates_batch_resume", func(t *testing.T) {
		bf := newBatchResumeBarrierFixture(t)
		var attempts atomic.Int32
		var activeAtRetryBoundary atomic.Bool
		retryEntered := make(chan struct{})
		bf.deps.RunWaitResume = func(ctx context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
			if attempts.Add(1) > 1 {
				_, active := bf.loop.Deliveries.coversBatchWorkerCompletion("session", "job-b", anchor.Envelope{}, pendingLoopWake{})
				activeAtRetryBoundary.Store(active)
				close(retryEntered)
				if err := delivery.Admitted(); err != nil {
					return nil, err
				}
				return &promptresult.Result{}, nil
			}
			bf.signalEntered()
			select {
			case <-bf.releaseCh:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return nil, errors.New("admission failed before Admitted")
		}
		bf.loop.SetDeps(bf.deps)
		bf.armAllWorkersIdle(t)

		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), "session", "job-a",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
		bf.waitEntered(t)
		if _, active := bf.loop.Deliveries.coversBatchWorkerCompletion("session", "job-b", anchor.Envelope{}, pendingLoopWake{}); active {
			t.Fatal("batchResumes must not activate before delivery.Admitted() succeeds")
		}
		bf.release()
		select {
		case <-retryEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for scheduled retry attempt")
		}
		bf.drain(t)
		if got := attempts.Load(); got != 2 {
			t.Fatalf("expected initial failure plus scheduled retry (2 attempts), got %d", got)
		}
		if activeAtRetryBoundary.Load() {
			t.Fatal("batchResumes was active at retry boundary before attempt 2 called Admitted()")
		}
		if _, active := bf.loop.Deliveries.coversBatchWorkerCompletion("session", "job-b", anchor.Envelope{}, pendingLoopWake{}); active {
			t.Fatal("batchResumes must remain inactive after retry completion")
		}
	})

	t.Run("cancellation_while_admission_in_flight_stops_retry", func(t *testing.T) {
		bf := newBatchResumeBarrierFixture(t)
		var attempts atomic.Int32
		bf.deps.RunWaitResume = func(ctx context.Context, _ string, _ WaitDelivery) (*promptresult.Result, error) {
			attempts.Add(1)
			bf.signalEntered()
			<-ctx.Done()
			return nil, ctx.Err()
		}
		bf.loop.SetDeps(bf.deps)
		bf.armAllWorkersIdle(t)

		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), "session", "job-a",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
		bf.waitEntered(t)
		if _, active := bf.loop.Deliveries.coversBatchWorkerCompletion("session", "job-b", anchor.Envelope{}, pendingLoopWake{}); active {
			t.Fatal("batchResumes must not activate before delivery.Admitted()")
		}

		bf.loop.StopSession(t.Context(), "session")
		bf.loop.Turns.WaitForAsyncTurns(t.Context())
		if _, stillWinner := bf.loop.Deliveries.waitWinner("session"); stillWinner {
			t.Fatal("expected waitWinner cleared after StopSession cancellation")
		}
		if _, active := bf.loop.Deliveries.coversBatchWorkerCompletion("session", "job-b", anchor.Envelope{}, pendingLoopWake{}); active {
			t.Fatal("batchResumes must remain inactive after cancellation")
		}
		if bf.loop.Turns.Active("session") {
			t.Fatal("expected promptActive released after cancellation")
		}
		if got := attempts.Load(); got != 1 {
			t.Fatalf("expected cancellation to stop retry loop at 1 attempt, got %d", got)
		}
	})
}

func TestAllWorkersIdleBatchResumeFailureRecoveryControls(t *testing.T) {

	t.Run("post_admission_failure_before_presentation_recovers_routed_sibling", func(t *testing.T) {
		bf := newBatchResumeBarrierFixture(t)
		records := bf.loop.Outcomes.For("session")
		bf.deps.RunPrompt = func(ctx context.Context, in HostWakeActionableInput) (*promptresult.Result, error) {
			bf.prompts.Add(1)
			ctx, outcome := actionoutcome.BeginTurn(ctx, records.Turns, in.SessionID, "recovery-turn")
			actionoutcome.Dispatch(ctx)
			outcome.Finish(nil, nil, "")
			return &promptresult.Result{}, nil
		}
		bf.admitAndHold(false, false, nil, errors.New("post-admission failure before presentation"))
		bf.armAllWorkersIdle(t)

		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), "session", "job-a",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
		bf.waitEntered(t)

		sibCtx, sibAction := actionoutcome.Capture(t.Context(), api.ContinuationActionFeedback)
		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(sibCtx, "session", "job-b",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
		sibAction.Commit(records, "session", nil)
		if got := bf.workerFinishedSubjects(); len(got) != 0 {
			t.Fatalf("expected job-b retained before failure, got early kicks %v", got)
		}
		heldTrail := bf.loop.Outcomes.Trails()["session"]
		if len(heldTrail.Defects) != 0 {
			t.Fatalf("defects while sibling held: %+v", heldTrail.Defects)
		}
		if len(heldTrail.Wakes) < 2 || heldTrail.Wakes[len(heldTrail.Wakes)-1].State != api.WakeStateQueued {
			t.Fatalf("expected nonterminal WakeStateQueued while held, got %+v", heldTrail.Wakes)
		}

		bf.drain(t)
		if _, stillCovered := bf.loop.Deliveries.coversBatchWorkerCompletion("session", "job-b", anchor.Envelope{}, pendingLoopWake{}); stillCovered {
			t.Fatal("stale batchResume survived failure")
		}
		if got := bf.workerFinishedSubjects(); len(got) != 1 || got[0] != "job-b" {
			t.Fatalf("expected recovered job-b kick, got %v", got)
		}
		if bf.prompts.Load() != 1 {
			t.Fatalf("expected 1 recovery prompt, got %d", bf.prompts.Load())
		}
		trail := bf.loop.Outcomes.Trails()["session"]
		if len(trail.Defects) != 0 {
			t.Fatalf("defects after recovery: %+v", trail.Defects)
		}
		if len(trail.Continuations) != 1 || trail.Continuations[0].State != api.ContinuationStateContinued || trail.Continuations[0].TurnID != "recovery-turn" {
			t.Fatalf("expected live continuation on recovery-turn, got %+v", trail.Continuations)
		}
		for _, w := range trail.Wakes {
			if w.Reason == api.WakeReasonLookupFailed {
				t.Fatalf("sibling prematurely resolved LookupFailed: %+v", trail.Wakes)
			}
		}
	})

	t.Run("concurrent_routing_and_post_admission_failure_preserves_live_tickets", func(t *testing.T) {
		bf := newBatchResumeBarrierFixture(t)
		records := bf.loop.Outcomes.For("session")
		var turnSeq atomic.Int32
		bf.deps.RunPrompt = func(ctx context.Context, in HostWakeActionableInput) (*promptresult.Result, error) {
			bf.prompts.Add(1)
			turnID := "recovery-turn"
			if turnSeq.Add(1) > 1 {
				turnID = "recovery-turn-2"
			}
			ctx, outcome := actionoutcome.BeginTurn(ctx, records.Turns, in.SessionID, turnID)
			actionoutcome.Dispatch(ctx)
			outcome.Finish(nil, nil, "")
			return &promptresult.Result{}, nil
		}
		bf.admitAndHold(false, false, nil, errors.New("concurrent post-admission failure"))
		bf.armAllWorkersIdle(t)

		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), "session", "job-a",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
		bf.waitEntered(t)

		start := make(chan struct{})
		var wg sync.WaitGroup
		for _, jobID := range []string{"job-b", "job-c"} {
			wg.Add(1)
			go func(id string) {
				defer wg.Done()
				<-start
				ctx, action := actionoutcome.Capture(t.Context(), api.ContinuationActionFeedback)
				bf.loop.Nudges.NudgeAfterWorkerJobTerminal(ctx, "session", id,
					anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
				action.Commit(records, "session", nil)
			}(jobID)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			bf.release()
		}()
		close(start)
		wg.Wait()
		bf.drain(t)

		trail := bf.loop.Outcomes.Trails()["session"]
		if len(trail.Defects) != 0 {
			t.Fatalf("unexpected defects: %+v", trail.Defects)
		}
		if len(trail.Continuations) != 2 {
			t.Fatalf("expected 2 live sibling continuations, got %+v", trail.Continuations)
		}
		for _, c := range trail.Continuations {
			if c.State != api.ContinuationStateContinued {
				t.Fatalf("expected Continued for every concurrent sibling, got %+v", trail.Continuations)
			}
		}
		for _, w := range trail.Wakes {
			if w.Reason == api.WakeReasonLookupFailed {
				t.Fatalf("concurrent sibling resolved LookupFailed: %+v", trail.Wakes)
			}
		}
	})
}

func TestAllWorkersIdleBatchResumeOwnershipAndCleanupControls(t *testing.T) {
	t.Run("lease_replacement_preserves_unobserved_sibling_and_successor", func(t *testing.T) {
		bf := newBatchResumeBarrierFixture(t)
		records := bf.loop.Outcomes.For("session")
		var sawSuccessorLease atomic.Bool
		bf.deps.RunPrompt = func(ctx context.Context, in HostWakeActionableInput) (*promptresult.Result, error) {
			bf.prompts.Add(1)
			ctx, outcome := actionoutcome.BeginTurn(ctx, records.Turns, in.SessionID, "recovery-after-replacement")
			actionoutcome.Dispatch(ctx)
			outcome.Finish(nil, nil, "")
			return &promptresult.Result{}, nil
		}
		bf.deps.RunWaitResume = func(ctx context.Context, sessionID string, delivery WaitDelivery) (*promptresult.Result, error) {
			if delivery.LeaseID == "lease-successor" {
				sawSuccessorLease.Store(true)
				if err := delivery.Admitted(); err != nil {
					return nil, err
				}
				return &promptresult.Result{}, nil
			}
			if err := delivery.Admitted(); err != nil {
				return nil, err
			}
			bf.signalEntered()
			select {
			case <-bf.releaseCh:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			finish := bf.loop.Admission.BeginPromptExecution(ctx, sessionID)
			bf.loop.Observations.ObservePrompt(ctx, sessionID)(inject.CoordinatorTurnFrame{
				ObservedWorkerJobIDs: []string{"job-a", "job-b"},
			})
			finish()
			return &promptresult.Result{}, nil
		}
		bf.loop.SetDeps(bf.deps)
		bf.armAllWorkersIdle(t)

		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), "session", "job-a",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
		bf.waitEntered(t)

		sibCtx, sibAct := actionoutcome.Capture(t.Context(), api.ContinuationActionFeedback)
		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(sibCtx, "session", "job-b",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
		sibAct.Commit(records, "session", nil)

		bf.loop.Deliveries.rememberWaitDelivery(
			t.Context(), "session", "lease-successor",
			awaitstore.Condition{Kind: string(WaitTriggerNextWorkerDone), Handles: []string{"job-other"}},
			WaitLease{},
		)
		if _, stillCovered := bf.loop.Deliveries.coversBatchWorkerCompletion("session", "job-b", anchor.Envelope{}, pendingLoopWake{}); stillCovered {
			t.Fatal("expected lease replacement to retire prior batchResume coverage")
		}

		bf.release()
		bf.loop.Turns.WaitForAsyncTurns(t.Context())
		if !sawSuccessorLease.Load() {
			t.Fatal("expected successor lease-successor to deliver cleanly without corruption")
		}
		if got := bf.workerFinishedSubjects(); len(got) != 1 || got[0] != "job-b" {
			t.Fatalf("expected replaced lease to recover unobserved job-b kick once, got %v", got)
		}
		if bf.prompts.Load() != 1 {
			t.Fatalf("expected 1 recovery prompt for unobserved job-b, got %d", bf.prompts.Load())
		}
		trail := bf.loop.Outcomes.Trails()["session"]
		if len(trail.Defects) != 0 {
			t.Fatalf("unexpected defects after replacement recovery: %+v", trail.Defects)
		}
		for _, w := range trail.Wakes {
			if w.Reason == api.WakeReasonLookupFailed {
				t.Fatalf("unobserved sibling resolved LookupFailed: %+v", trail.Wakes)
			}
		}
	})

	t.Run("stale_observe_prompt_and_stale_admitted_cannot_clobber_successor", func(t *testing.T) {
		f := newQueuedWaitFixture(t)
		winner1 := f.loop.Deliveries.rememberWaitDelivery(
			t.Context(), "session", "lease-1",
			awaitstore.Condition{Kind: string(WaitTriggerAllWorkersIdle)}, WaitLease{},
		)
		lease1Ctx := actionoutcome.WithLease(t.Context(), "lease-1", &actionoutcome.Handoff{})
		staleObserve := f.loop.Observations.ObservePrompt(lease1Ctx, "session")

		winner2 := f.loop.Deliveries.rememberWaitDelivery(
			t.Context(), "session", "lease-2",
			awaitstore.Condition{Kind: string(WaitTriggerAllWorkersIdle)}, WaitLease{},
		)
		entry2 := &activeBatchResume{leaseID: "lease-2", winner: winner2}
		testutil.FailErr(t, "admit winner2", f.loop.Deliveries.markWaitWinnerDelivered(t.Context(), "session", winner2, entry2))

		staleEntry1 := &activeBatchResume{leaseID: "lease-1", winner: winner1}
		testutil.FailErr(t, "stale winner1 admit", f.loop.Deliveries.markWaitWinnerDelivered(t.Context(), "session", winner1, staleEntry1))
		staleObserve(inject.CoordinatorTurnFrame{ObservedWorkerJobIDs: []string{"job-lease2"}})
		f.loop.Observations.ObservePrompt(t.Context(), "session")(inject.CoordinatorTurnFrame{ObservedWorkerJobIDs: []string{"job-lease2"}})

		if got, covered := f.loop.Deliveries.coversBatchWorkerCompletion("session", "job-lease2", anchor.Envelope{}, pendingLoopWake{}); !covered || got.leaseID != "lease-2" {
			t.Fatalf("stale callbacks clobbered lease-2: covered=%v got=%+v", covered, got)
		}

		lease2Ctx := actionoutcome.WithLease(t.Context(), "lease-2", &actionoutcome.Handoff{})
		f.loop.Observations.ObservePrompt(lease2Ctx, "session")(inject.CoordinatorTurnFrame{ObservedWorkerJobIDs: []string{"job-lease2"}})
		if _, covered := f.loop.Deliveries.coversBatchWorkerCompletion("session", "job-lease2", anchor.Envelope{}, pendingLoopWake{}); covered {
			t.Fatal("matching lease-2 ObservePrompt failed to retire lease-2")
		}
	})

	t.Run("cleanup_racing_admission_leaves_no_stale_coverage", func(t *testing.T) {
		f := newQueuedWaitFixture(t)
		for range 64 {
			winner := f.loop.Deliveries.rememberWaitDelivery(
				t.Context(), "session", "lease-race",
				awaitstore.Condition{Kind: string(WaitTriggerAllWorkersIdle)}, WaitLease{},
			)
			entry := &activeBatchResume{leaseID: "lease-race", winner: winner}
			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				_ = f.loop.Deliveries.markWaitWinnerDelivered(t.Context(), "session", winner, entry)
			}()
			go func() {
				defer wg.Done()
				<-start
				f.loop.Deliveries.closeWinner(t.Context(), "session", api.WakeReasonSessionClosed)
			}()
			close(start)
			wg.Wait()

			f.loop.Deliveries.closeWinner(t.Context(), "session", api.WakeReasonSessionClosed)
			if _, held := f.loop.Deliveries.waitWinner("session"); held {
				t.Fatal("waitWinner remained set after cleanup racing admission")
			}
			if _, covered := f.loop.Deliveries.coversBatchWorkerCompletion("session", "job-race", anchor.Envelope{}, pendingLoopWake{}); covered {
				t.Fatal("stale batchResumes survived cleanup racing admission")
			}
		}
	})
}

func TestSameResultVsDistinctResultDeliveryBoundary(t *testing.T) {
	t.Run("run_scoped_atomic_kick_dedup", func(t *testing.T) {
		bf := newBatchResumeBarrierFixture(t)
		bf.loop.SetDeps(bf.deps)

		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				bf.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), "session", "job-same",
					anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
			}()
		}
		close(start)
		wg.Wait()
		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), "session", "job-distinct",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
		bf.loop.Turns.WaitForAsyncTurns(t.Context())

		sameCount, distinctCount := 0, 0
		for _, s := range bf.workerFinishedSubjects() {
			switch s {
			case "job-same":
				sameCount++
			case "job-distinct":
				distinctCount++
			}
		}
		if sameCount != 1 || distinctCount != 1 {
			t.Fatalf("expected same=1 distinct=1, got same=%d distinct=%d", sameCount, distinctCount)
		}
	})

	t.Run("delivery_boundary_dedup_without_time_window", func(t *testing.T) {
		f := newQueuedWaitFixture(t)
		f.deps.WorkflowSource = nil
		f.deps.WorkerCycleIdle = func(context.Context, *api.Session, string) (bool, error) { return true, nil }
		kicks := &kick.KickEngine{}
		f.deps.QueueInform = func(_ context.Context, sessionID string, inform anchor.ID, env anchor.Envelope) {
			if inform == anchor.WorkerTaskFinished {
				kicks.QueueDeferred(sessionID, anchor.InformRender(inform), kick.WithSubject(env.Subject))
			}
		}
		f.loop.SetDeps(f.deps)

		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				f.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), "session", "job-same-notimer",
					anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
			}()
		}
		close(start)
		wg.Wait()
		f.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), "session", "job-distinct-notimer",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
		f.loop.Turns.WaitForAsyncTurns(t.Context())

		pending := kicks.PendingKickIDsUnless("session", nil)
		if len(pending) != 2 {
			t.Fatalf("expected kick.KickEngine to coalesce 4 same + 1 distinct into 2 kicks without time window, got %d (%v)",
				len(pending), pending)
		}
	})
}

func TestAllWorkersIdleBatchResumeRealPolicyRecoveryControls(t *testing.T) {
	settledHistory := []api.Message{
		{Role: api.MessageRoleUser, Visibility: api.MessageVisibilityTranscript, Content: "coordinate workers"},
		{
			Role:          api.MessageRoleAssistant,
			Content:       `<task agent_type="repo-researcher" job_id="job-a" state="complete"><summary>done</summary></task>`,
			WorkerSummary: &api.WorkerSummaryMeta{WorkerID: "job-a", Status: api.WorkerSummaryStatusComplete},
		},
		{
			Role:          api.MessageRoleAssistant,
			Content:       `<task agent_type="repo-researcher" job_id="job-b" state="complete"><summary>done</summary></task>`,
			WorkerSummary: &api.WorkerSummaryMeta{WorkerID: "job-b", Status: api.WorkerSummaryStatusComplete},
		},
		{
			Role:       api.MessageRoleAssistant,
			Visibility: api.MessageVisibilityTranscript,
			Kind:       api.MessageKindCompletionReport,
			Content:    "done",
		},
	}
	if HostWakeActionableFromHistory(settledHistory, surface.ImplementSessionState{}) {
		t.Fatal("settledHistory fixture must be non-actionable under real HostWakeActionableFromHistory")
	}

	t.Run("omitted_job_recovers_despite_settled_closeout_and_transient_read_failure", func(t *testing.T) {
		bf := newBatchResumeBarrierFixture(t)
		records := bf.loop.Outcomes.For("session")
		var inRecovery atomic.Bool
		var owedFaultInjected atomic.Bool
		var getMsgFaultInjected atomic.Bool
		var settledCheckedAfterFault atomic.Bool
		recoveredCh := make(chan struct{})
		bf.deps.CompletionOwed = func(_ context.Context, _ string, jobID string) (bool, error) {
			if jobID == "job-b" && inRecovery.Load() && owedFaultInjected.CompareAndSwap(false, true) {
				return false, errors.New("transient completion read failure")
			}
			return true, nil
		}
		bf.deps.HostWakeActionable = BuildHostWakeActionable(HostWakeActionableDeps{
			GetMessages: func(context.Context, string) ([]api.Message, error) {
				if inRecovery.Load() && getMsgFaultInjected.CompareAndSwap(false, true) {
					return nil, errors.New("transient transcript read failure")
				}
				if getMsgFaultInjected.Load() {
					settledCheckedAfterFault.Store(true)
				}
				return settledHistory, nil
			},
			GetSession: func(context.Context, string) (*api.Session, error) { return &api.Session{ID: "session"}, nil },
			ImplementSessionState: func(context.Context, *api.Session) surface.ImplementSessionState {
				return surface.ImplementSessionState{}
			},
		})
		bf.deps.RunPrompt = func(ctx context.Context, in HostWakeActionableInput) (*promptresult.Result, error) {
			bf.prompts.Add(1)
			ctx, outcome := actionoutcome.BeginTurn(ctx, records.Turns, in.SessionID, "real-policy-recovery-turn")
			actionoutcome.Dispatch(ctx)
			outcome.Finish(nil, nil, "")
			close(recoveredCh)
			return &promptresult.Result{}, nil
		}
		bf.admitAndHold(false, true, []string{"job-a"}, nil)
		bf.armAllWorkersIdle(t)

		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), "session", "job-a",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
		bf.waitEntered(t)

		sibCtx, sibAction := actionoutcome.Capture(t.Context(), api.ContinuationActionFeedback)
		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(sibCtx, "session", "job-b",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
		sibAction.Commit(records, "session", nil)

		inRecovery.Store(true)
		bf.release()
		select {
		case <-recoveredCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for omitted job-b recovery after transient read failure")
		}
		bf.drain(t)

		if !owedFaultInjected.Load() || !getMsgFaultInjected.Load() || !settledCheckedAfterFault.Load() {
			t.Fatalf("expected recovery-phase faults and settled check: owedFault=%v getMsgFault=%v settledAfter=%v",
				owedFaultInjected.Load(), getMsgFaultInjected.Load(), settledCheckedAfterFault.Load())
		}
		if got := bf.workerFinishedSubjects(); len(got) != 1 || got[0] != "job-b" {
			t.Fatalf("expected exactly one recovered job-b kick, got %v", got)
		}
		if bf.prompts.Load() != 1 {
			t.Fatalf("expected exactly 1 recovery prompt, got %d", bf.prompts.Load())
		}
		trail := bf.loop.Outcomes.Trails()["session"]
		if len(trail.Defects) != 0 {
			t.Fatalf("unexpected defects: %+v", trail.Defects)
		}
		if len(trail.Continuations) != 1 || trail.Continuations[0].State != api.ContinuationStateContinued || trail.Continuations[0].TurnID != "real-policy-recovery-turn" {
			t.Fatalf("expected live continuation on real-policy-recovery-turn, got %+v", trail.Continuations)
		}
		for _, w := range trail.Wakes {
			if w.State == api.WakeStateDropped && (w.Reason == api.WakeReasonLookupFailed || w.Reason == api.WakeReasonNonActionable) {
				t.Fatalf("omitted job-b was dropped by policy/lookup failure: %+v", trail.Wakes)
			}
		}
	})

	t.Run("ordinary_non_batch_post_turn_drain_still_honors_settled_policy", func(t *testing.T) {
		bf := newBatchResumeBarrierFixture(t)
		records := bf.loop.Outcomes.For("session")
		bf.deps.HostWakeActionable = BuildHostWakeActionable(HostWakeActionableDeps{
			GetMessages: func(context.Context, string) ([]api.Message, error) { return settledHistory, nil },
			GetSession:  func(context.Context, string) (*api.Session, error) { return &api.Session{ID: "session"}, nil },
			ImplementSessionState: func(context.Context, *api.Session) surface.ImplementSessionState {
				return surface.ImplementSessionState{}
			},
		})
		bf.loop.SetDeps(bf.deps)

		finish := bf.loop.Admission.BeginPromptExecution(t.Context(), "session")
		ctx, action := actionoutcome.Capture(t.Context(), api.ContinuationActionFeedback)
		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(ctx, "session", "job-b",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
		action.Commit(records, "session", nil)
		finish()
		bf.loop.Nudges.DrainPending(t.Context(), "session")
		bf.loop.Turns.WaitForAsyncTurns(t.Context())

		if bf.prompts.Load() != 0 {
			t.Fatalf("expected settled non-batch post-turn drain to skip prompt, got %d", bf.prompts.Load())
		}
		trail := bf.loop.Outcomes.Trails()["session"]
		if len(trail.Defects) != 0 {
			t.Fatalf("unexpected defects: %+v", trail.Defects)
		}
		if len(trail.Wakes) != 1 || trail.Wakes[0].State != api.WakeStateSkipped || trail.Wakes[0].Reason != api.WakeReasonNonActionable {
			t.Fatalf("expected WakeStateSkipped/WakeReasonNonActionable on settled non-batch drain, got %+v", trail.Wakes)
		}
	})
}
