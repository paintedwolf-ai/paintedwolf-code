package loopwake

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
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
	q.holdForRelease(newSettlementWake("run"), "")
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
