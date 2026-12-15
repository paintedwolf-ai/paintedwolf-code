package loopwake

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/pkg/api"
)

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
		if bf.batchResumeActive() {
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
