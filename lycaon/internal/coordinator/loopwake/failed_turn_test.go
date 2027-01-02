package loopwake

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/promptresult"
)

func TestFailedTurnHoldsQueuedPhaseWakeUntilExplicitExecution(t *testing.T) {
	f := newQueuedWaitFixture(t)
	var blocked atomic.Bool
	f.deps.HostTurnBlocked = func(context.Context, string) bool { return blocked.Load() }
	f.loop.SetDeps(f.deps)
	finish := f.loop.Admission.BeginPromptExecution(t.Context(), "session")
	f.loop.Nudges.Nudge(t.Context(), "session", anchor.PhaseAdvanced, "", "", anchor.Envelope{})
	blocked.Store(true)
	f.drain(t, finish)
	f.loop.Nudges.DrainPending(t.Context(), "session")
	if f.prompts.Load() != 0 || !f.loop.Nudges.HasPendingLoopWakes("session") {
		t.Fatalf("prompts=%d, pending=%v", f.prompts.Load(), f.loop.Nudges.HasPendingLoopWakes("session"))
	}
	release, ok := f.loop.Turns.BeginUserTurnSettlement(t.Context(), "session")
	if !ok {
		t.Fatal("held wake prevented failed-turn settlement")
	}
	release()
	blocked.Store(false)
	f.loop.Nudges.DrainPending(t.Context(), "session")
	f.loop.Turns.WaitForAsyncTurns(t.Context())
	if f.prompts.Load() != 1 {
		t.Fatalf("resumed prompts=%d", f.prompts.Load())
	}
}

func TestFailedTurnPreservesUndeliveredWaitResultWithoutRetry(t *testing.T) {
	f := newQueuedWaitFixture(t)
	var blocked atomic.Bool
	f.deps.HostTurnBlocked = func(context.Context, string) bool { return blocked.Load() }
	var resumes atomic.Int32
	f.deps.RunWaitResume = func(_ context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
		resumes.Add(1)
		return &promptresult.Result{}, delivery.Admitted()
	}
	f.loop.SetDeps(f.deps)
	f.arm(t)
	finish := f.loop.Admission.BeginPromptExecution(t.Context(), "session")
	blocked.Store(true)
	f.loop.Nudges.Nudge(t.Context(), "session", anchor.ProcessFinished, "", "target", anchor.Envelope{})
	f.drain(t, finish)
	if f.prompts.Load() != 0 || resumes.Load() != 0 {
		t.Fatal("failed turn resumed automatically")
	}
	winner, ok := f.loop.Deliveries.waitWinner("session")
	if !ok || winner.waiting.Load() {
		t.Fatalf("wait result missing or its delivery failed: %+v", winner)
	}
	blocked.Store(false)
	f.loop.Nudges.DrainPending(t.Context(), "session")
	f.loop.Turns.WaitForAsyncTurns(t.Context())
	if _, ok := f.loop.Deliveries.waitWinner("session"); ok || resumes.Load() != 1 {
		t.Fatalf("wait delivery: pending=%v resumes=%d", ok, resumes.Load())
	}
}

func TestWorkflowReleaseWakesAfterFailedTurn(t *testing.T) {
	t.Run("direct_workflow_release_bypasses_turn_block", func(t *testing.T) {
		f := newQueuedWaitFixture(t)
		var blocked atomic.Bool
		blocked.Store(true)
		f.deps.HostTurnBlocked = func(context.Context, string) bool { return blocked.Load() }
		f.loop.SetDeps(f.deps)

		f.loop.Nudges.ResumeWorkflow(t.Context(), "session", anchor.FeedbackReceived)
		f.loop.Turns.WaitForAsyncTurns(t.Context())
		if f.prompts.Load() != 1 || f.loop.Nudges.HasPendingLoopWakes("session") {
			t.Fatalf("prompts=%d, pending=%v; want 1 prompt and no pending wakes", f.prompts.Load(), f.loop.Nudges.HasPendingLoopWakes("session"))
		}
	})

	t.Run("deferred_workflow_release_drains_behind_held_auto_wake", func(t *testing.T) {
		f := newQueuedWaitFixture(t)
		var blocked atomic.Bool
		blocked.Store(true)
		f.deps.HostTurnBlocked = func(context.Context, string) bool { return blocked.Load() }
		f.loop.SetDeps(f.deps)

		finish := f.loop.Admission.BeginPromptExecution(t.Context(), "session")
		f.loop.Nudges.Nudge(t.Context(), "session", anchor.PhaseAdvanced, "", "", anchor.Envelope{})
		f.loop.Nudges.ResumeWorkflow(t.Context(), "session", anchor.FeedbackReceived)
		f.drain(t, finish)

		if f.prompts.Load() != 1 {
			t.Fatalf("prompts=%d, want 1 for workflow release after failed turn", f.prompts.Load())
		}
		if !f.loop.Nudges.HasPendingLoopWakes("session") {
			t.Fatal("expected non-release auto wake to remain held while turn is blocked")
		}
	})
}
