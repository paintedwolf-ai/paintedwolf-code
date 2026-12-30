package loopwake

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testutil"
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
				staleBefore := staleIdle(t, h)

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
				if stale := staleIdle(t, h); stale != staleBefore {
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

func staleIdle(t *testing.T, h *wholeSetHarness) bool {
	t.Helper()
	stale, err := h.loop.Waits.isStaleIdleAfterHostSleep(t.Context(), h.sessionID)
	testutil.FailErr(t, "read whether the hold is stale", err)
	return stale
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
				if got := staleIdle(t, h); got != want {
					t.Fatalf("stale idle = %v, want %v", got, want)
				}
				h.loop.Waits.breakSleep(t.Context(), h.sessionID, "worker.task.finished", true)
				h.loop.Waits.rearmSleepAfterSkip(t.Context(), h.sessionID)
				if got := staleIdle(t, h); got != want {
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

// A broken hold lasts only until a turn starts. A wake skipped after that turn
// continues the hold the turn left, or nothing when it left none.
func TestSkipRearmContinuesOnlyTheHoldTheLastTurnLeft(t *testing.T) {
	kinds := []SleepHoldKind{
		SleepHoldExplicitWait, SleepHoldParkedProgram, SleepHoldPendingAsk, SleepHoldHumanApproval,
		SleepHoldHostObligation, SleepHoldWorkflowObligation, SleepHoldIdleAfterHost,
	}
	arm := func(kind SleepHoldKind, turnID string) sleepArm {
		return sleepArm{
			until: time.Now().UTC().Add(time.Hour), reason: "fixture", triggers: AwaitUserWaitTriggers(false),
			mover: SleepMoverHost, holdKind: kind, origin: TurnOriginHost, trigger: string(kind), turnID: turnID,
		}
	}
	for _, kind := range kinds {
		for _, turnLeavesHold := range []bool{false, true} {
			name := string(kind) + "/turn leaves no hold"
			if turnLeavesHold {
				name = string(kind) + "/turn leaves a hold"
			}
			t.Run(name, func(t *testing.T) {
				h := newWholeSetHarness(t, "sess-broken-turn")
				ctx := t.Context()
				h.loop.Waits.enterSleep(ctx, h.sessionID, arm(kind, "turn-before"))
				h.loop.Waits.breakSleep(ctx, h.sessionID, "worker.task.finished", true)

				finishTurn := h.loop.Admission.BeginPromptExecution(ctx, h.sessionID)
				if turnLeavesHold {
					h.loop.Waits.enterSleep(ctx, h.sessionID, arm(SleepHoldExplicitWait, "turn-after"))
				}
				finishTurn()
				if h.loop.Waits.IsSleeping(h.sessionID) != turnLeavesHold {
					t.Fatalf("after the turn sleeping = %v, want %v", !turnLeavesHold, turnLeavesHold)
				}
				// A later worker wake breaks whatever the turn left, then is skipped.
				h.loop.Waits.breakSleep(ctx, h.sessionID, "worker.task.finished", true)
				h.loop.Waits.rearmSleepAfterSkip(ctx, h.sessionID)
				rec, sleeping := h.loop.Waits.ActiveSleepRecord(h.sessionID)
				if !turnLeavesHold {
					if sleeping {
						t.Fatalf("skipped wake re-armed the hold broken before the turn: %+v", rec)
					}
					return
				}
				if !sleeping || rec.Kind != SleepHoldExplicitWait || rec.TurnID != "turn-after" {
					t.Fatalf("re-armed hold = (%v, %+v), want the explicit wait from turn-after", sleeping, rec)
				}
			})
		}
	}
}
