package loopwake

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

// A skipped wake re-arms the hold it interrupted, so the hold's own release
// still ends the sleep and the stale-idle decision does not change.
func TestSkipRearmKeepsTheHoldItContinues(t *testing.T) {
	holds := []struct {
		name                  string
		ask, approval, hostOb bool
		kind                  SleepHoldKind
	}{
		{name: "pending ask", ask: true, kind: SleepHoldPendingAsk},
		{name: "human approval", approval: true, kind: SleepHoldHumanApproval},
		{name: "host obligation", hostOb: true, kind: SleepHoldHostObligation},
	}
	interruptions := []struct {
		name      string
		interrupt func(*Waits, string)
	}{
		{name: "armed", interrupt: func(*Waits, string) {}},
		{name: "broken by a wake", interrupt: func(w *Waits, id string) { w.breakSleep(t.Context(), id, "worker.task.finished", true) }},
	}
	for _, hold := range holds {
		for _, interruption := range interruptions {
			t.Run(hold.name+"/"+interruption.name, func(t *testing.T) {
				wf := &toggleHoldWF{
					run:        &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
					pendingAsk: hold.ask, approvalWait: hold.approval, hostObligation: hold.hostOb,
					holdKinds: []string{"scan"},
				}
				h := newWholeSetHarness(t, "sess-rearm")
				h.setWorkflow(workflowFixturePorts(wf))
				h.setReading(workeroutcomes.ParentReading{Known: true}, nil)
				if cont := h.loop.Waits.OnTurnComplete(t.Context(), h.sessionID, TurnSettlementFacts{Origin: TurnOriginHost, TurnID: "turn-held"}); cont != UserTurnContinues {
					t.Fatalf("continuation = %v, want UserTurnContinues for a genuine hold", cont)
				}
				before, ok := h.loop.Waits.ActiveSleepRecord(h.sessionID)
				if !ok || before.Kind != hold.kind {
					t.Fatalf("armed hold = (%v, %+v), want kind %s", ok, before, hold.kind)
				}
				staleBefore := h.loop.Waits.isStaleIdleAfterHostSleep(t.Context(), h.sessionID)

				interruption.interrupt(h.loop.Waits, h.sessionID)
				h.loop.Waits.rearmSleepAfterSkip(t.Context(), h.sessionID)

				after, ok := h.loop.Waits.ActiveSleepRecord(h.sessionID)
				if !ok {
					t.Fatal("re-arm left the session without its hold")
				}
				if after.Kind != before.Kind || after.Origin != before.Origin || after.HoldOwner != before.HoldOwner ||
					after.Trigger != before.Trigger || after.TurnID != before.TurnID || after.LeaseID != before.LeaseID ||
					after.ObservedGeneration != before.ObservedGeneration || after.HasGeneration != before.HasGeneration {
					t.Fatalf("re-arm changed the hold:\nbefore %+v\nafter  %+v", before, after)
				}
				if stale := h.loop.Waits.isStaleIdleAfterHostSleep(t.Context(), h.sessionID); stale != staleBefore {
					t.Fatalf("stale idle decision changed across re-arm: %v -> %v", staleBefore, stale)
				}

				wf.setHolds(false, false, false)
				h.loop.Nudges.DrainPending(t.Context(), h.sessionID)
				if h.loop.Waits.IsSleeping(h.sessionID) {
					rec, _ := h.loop.Waits.ActiveSleepRecord(h.sessionID)
					t.Fatalf("released %s hold left the re-armed sleep armed: %+v", hold.name, rec)
				}
			})
		}
	}
}

// Only an idle-after-host hold yields to an owed worker result, whoever moves
// it and whether or not a skipped wake re-armed it.
func TestStaleIdleDecisionFollowsHoldKind(t *testing.T) {
	kinds := []SleepHoldKind{
		SleepHoldExplicitWait, SleepHoldParkedProgram, SleepHoldPendingAsk, SleepHoldHumanApproval,
		SleepHoldHostObligation, SleepHoldWorkflowObligation, SleepHoldIdleAfterHost,
	}
	for _, kind := range kinds {
		for _, mover := range []SleepMover{SleepMoverUser, SleepMoverHost} {
			t.Run(string(kind)+"/"+string(mover), func(t *testing.T) {
				h := newWholeSetHarness(t, "sess-stale-kind")
				h.loop.Waits.enterSleep(t.Context(), h.sessionID, sleepArm{
					until: time.Now().UTC().Add(time.Hour), reason: "fixture",
					triggers: AwaitUserWaitTriggers(false), mover: mover, holdKind: kind,
				})
				want := kind == SleepHoldIdleAfterHost
				if got := h.loop.Waits.isStaleIdleAfterHostSleep(t.Context(), h.sessionID); got != want {
					t.Fatalf("stale idle = %v, want %v", got, want)
				}
				h.loop.Waits.breakSleep(t.Context(), h.sessionID, "worker.task.finished", true)
				h.loop.Waits.rearmSleepAfterSkip(t.Context(), h.sessionID)
				if got := h.loop.Waits.isStaleIdleAfterHostSleep(t.Context(), h.sessionID); got != want {
					t.Fatalf("stale idle after re-arm = %v, want %v", got, want)
				}
			})
		}
	}
}

// A re-arm with no hold to continue arms nothing.
func TestSkipRearmWithoutAHoldArmsNothing(t *testing.T) {
	h := newWholeSetHarness(t, "sess-no-hold")
	h.loop.Waits.rearmSleepAfterSkip(context.Background(), h.sessionID)
	if h.loop.Waits.IsSleeping(h.sessionID) {
		t.Fatal("re-arm armed a sleep with no hold to continue")
	}
}
