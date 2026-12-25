package loopwake

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestHasPendingLoopWakes(t *testing.T) {
	engine := NewLoopEngine()
	const id = "sess-pending"

	if engine.Nudges.HasPendingLoopWakes(id) {
		t.Fatal("expected no pending wakes on fresh engine")
	}

	engine.Nudges.enqueuePending(id, pendingLoopWake{wake: anchor.WorkerTaskFinished, seq: engine.Nudges.nudgeSeq.Add(1)})
	if !engine.Nudges.HasPendingLoopWakes(id) {
		t.Fatal("expected pending prompt-execution wake")
	}

	engine.Nudges.sessionPendingQueue(id).pop()
	if engine.Nudges.HasPendingLoopWakes(id) {
		t.Fatal("expected pending cleared after pop")
	}

	engine.Nudges.deferNudge(t.Context(), id, pendingLoopWake{wake: anchor.LegFinished})
	if !engine.Nudges.HasPendingLoopWakes(id) {
		t.Fatal("expected deferred worker-cycle wake")
	}
}

func TestContinuationOwnsSettlementAcrossHoldRelease(t *testing.T) {
	engine := NewLoopEngine()
	const id = "session"
	q := engine.Nudges.sessionPendingQueue(id)
	q.holdForRelease(newSettlementWake("run"), api.WakeReasonActiveHold)
	if !engine.Nudges.HasPendingLoopWakes(id) {
		t.Fatal("held continuation lost ownership")
	}

	started := make(chan struct{})
	claimed := make(chan bool, 1)
	q.release(&q.held, func(item *pendingLoopWake) {
		go func() {
			close(started)
			release, ok := engine.Turns.BeginUserTurnSettlement(t.Context(), id)
			release()
			claimed <- ok
		}()
		<-started
		item.seq = engine.Nudges.nextSequence()
	})
	if <-claimed {
		t.Fatal("settlement displaced a released continuation")
	}
	if next, ok := q.pop(); !ok || !next.settlementContinuation || next.runID != "run" {
		t.Fatalf("released continuation = %+v, present = %v", next, ok)
	}
	release, ok := engine.Turns.BeginUserTurnSettlement(t.Context(), id)
	defer release()
	if !ok {
		t.Fatal("settlement blocked after consuming the continuation")
	}
}

func TestCancelledAdmissionCannotResurrectSettlementRecovery(t *testing.T) {
	for _, reason := range []api.WakeReason{api.WakeReasonSessionClosed, api.WakeReasonUserStopped, api.WakeReasonRewound} {
		for _, outcome := range []string{"success", "failure"} {
			t.Run(string(reason)+"/"+outcome, func(t *testing.T) {
				h := newWholeSetHarness(t, "session")
				deps := h.loop.Admission.loopDeps()
				original := deps.GetSession
				deps.GetSession = func(ctx context.Context, id string) (*api.Session, error) {
					h.loop.Nudges.ClearPending(id, reason)
					if outcome == "failure" {
						return nil, errors.New("cancelled admission")
					}
					return original(ctx, id)
				}
				h.loop.Admission.setDeps(deps)
				facts := TurnSettlementFacts{RunID: "run-1", OpenRequiredProgress: true}
				result := h.loop.Waits.OnTurnComplete(t.Context(), h.sessionID, facts)
				if result != UserTurnContinues || h.loop.Nudges.HasPendingLoopWakes(h.sessionID) || h.promptCount.Load() != 0 {
					t.Fatalf("cancelled admission = %v, pending = %t, prompts = %d", result, h.loop.Nudges.HasPendingLoopWakes(h.sessionID), h.promptCount.Load())
				}
				deps.GetSession = original
				h.loop.Admission.setDeps(deps)
				for range defaultMaxUnchangedContinuations {
					h.loop.Waits.OnTurnComplete(t.Context(), h.sessionID, facts)
					h.loop.Turns.WaitForAsyncTurns(t.Context())
				}
				if h.promptCount.Load() != defaultMaxUnchangedContinuations || h.loop.Nudges.HasPendingLoopWakes(h.sessionID) {
					t.Fatalf("successor prompts = %d, pending = %t", h.promptCount.Load(), h.loop.Nudges.HasPendingLoopWakes(h.sessionID))
				}
			})
		}
	}
}
