package loopwake

import (
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
)

// Wait subscription invariants: trigger parsing edges, match matrix exhaustiveness,
// always-wake overrides, defer logic, and dedup stability.

func TestWaitEventMatchesTimerTrigger(t *testing.T) {
	triggers := []WaitTrigger{WaitTriggerTimer}
	if !waitEventMatches(triggers, waitMatchInput{Wake: anchor.WaitTimerFired}) {
		t.Fatal("anchor.WaitTimerFired must match WaitTriggerTimer")
	}
	if waitEventMatches([]WaitTrigger{WaitTriggerNextWorkerDone}, waitMatchInput{Wake: anchor.WaitTimerFired}) {
		t.Fatal("anchor.WaitTimerFired must not match next_worker_done")
	}
}

func TestWaitEventMatchesOverlayPromoteDue(t *testing.T) {
	triggers := []WaitTrigger{WaitTriggerOverlayPromote}
	if !waitEventMatches(triggers, waitMatchInput{Wake: anchor.WorkerTaskFinished, OverlayPromoteDue: true}) {
		t.Fatal("overlay_promote_pending must match when OverlayPromoteDue is true")
	}
	if waitEventMatches(triggers, waitMatchInput{Wake: anchor.WorkerTaskFinished, OverlayPromoteDue: false}) {
		t.Fatal("overlay_promote_pending must not match when no pending promote")
	}
}

func TestSleepingSubscriptionDistinguishesWakeAdmissionFromSatisfaction(t *testing.T) {
	loop := NewLoopEngine()
	loop.SetDeps(leaseTestDeps(newLeaseRecorder()))
	ctx := t.Context()
	const sessionID = "sleeping"
	loop.Waits.EnterSleep(ctx, sessionID, time.Now().Add(time.Hour), "scan", []WaitTrigger{WaitTriggerTimer, WaitTriggerScanDone}, nil, SleepMoverHost, SleepHoldNone)
	defer loop.Waits.StopSleep(ctx, sessionID)
	for _, tc := range []struct {
		wake, inform      anchor.ID
		accepted, matched bool
	}{
		{anchor.PhaseAdvanced, "", true, false},
		{"", anchor.GateBlocked, true, false},
		{anchor.ScanFinished, "", true, true},
		{anchor.ProcessFinished, "", false, false},
		{anchor.GateBlocked, "", false, false},
		{"undeclared.nudge", "undeclared.inform", false, false},
	} {
		event := pendingLoopWake{wake: tc.wake, inform: tc.inform}
		_, accepted, _ := loop.Subscriptions.waitWakeAccepted(ctx, sessionID, event)
		matched := loop.Subscriptions.matchesActiveWait(ctx, sessionID, event)
		if accepted != tc.accepted || matched != tc.matched || !loop.Waits.IsSleeping(sessionID) {
			t.Fatalf("wake %q inform %q: admitted=%v matched=%v sleeping=%v, want %v/%v/true", tc.wake, tc.inform, accepted, matched, loop.Waits.IsSleeping(sessionID), tc.accepted, tc.matched)
		}
	}
}

func TestWaitEventMatchesLegFinishedRoutedLikeWorkerDone(t *testing.T) {
	triggers := []WaitTrigger{WaitTriggerNextWorkerDone}
	if !waitEventMatches(triggers, waitMatchInput{
		Wake:            anchor.LegFinished,
		CompletingJobID: "job-1",
	}) {
		t.Fatal("leg-finished with a completing job must match next_worker_done")
	}
}

func TestShouldDeferForAllWorkersIdleAllWorkersIdleOnly(t *testing.T) {
	// All-workers-idle-only subscription with a per-job completion → defer until idle.
	triggers := []WaitTrigger{WaitTriggerAllWorkersIdle}
	if !shouldDeferForAllWorkersIdle(triggers, anchor.WorkerTaskFinished, "job-1") {
		t.Fatal("expected defer for all_workers_idle-only subscription")
	}
}

func TestShouldDeferForAllWorkersIdleNextWorkerSubscribed(t *testing.T) {
	// Both all-workers-idle and next-worker-done subscribed → don't defer, the per-job wake fires.
	triggers := []WaitTrigger{WaitTriggerAllWorkersIdle, WaitTriggerNextWorkerDone}
	if shouldDeferForAllWorkersIdle(triggers, anchor.WorkerTaskFinished, "job-1") {
		t.Fatal("must not defer when next_worker_done also subscribed")
	}
}

func TestShouldDeferForAllWorkersIdleWrongNudge(t *testing.T) {
	// Timer trigger has nothing to do with the all-workers-idle defer policy.
	if shouldDeferForAllWorkersIdle([]WaitTrigger{WaitTriggerAllWorkersIdle}, anchor.WaitTimerFired, "") {
		t.Fatal("timer nudge must not engage the all_workers_idle defer")
	}
}

func TestIsAlwaysWakeInformCoversCriticalIDs(t *testing.T) {
	// These informs bypass the wait subscription matrix because dropping them would
	// leave the coordinator stuck.
	for _, id := range []anchor.ID{
		anchor.GateBlocked,
		anchor.FeedbackPending,
		anchor.FeedbackReceived,
		anchor.ComposeDone,
		anchor.PhaseAdvanced,
	} {
		if !isAlwaysWakeInform(id) {
			t.Errorf("inform %q must be always-wake", id)
		}
	}
}

func TestIsAlwaysWakeInformRejectsUnknown(t *testing.T) {
	for _, id := range []anchor.ID{"", "  ", anchor.WorkerTaskFinished, anchor.LegFinished, anchor.WaitTimerFired} {
		if isAlwaysWakeInform(id) {
			t.Errorf("inform %q should not be always-wake", id)
		}
	}
}

func TestIsAlwaysWakeNudgeOnlyPhaseAdvanced(t *testing.T) {
	if !isAlwaysWakeNudge(anchor.PhaseAdvanced) {
		t.Fatal("PhaseAdvanced must be always-wake")
	}
	for _, n := range []anchor.ID{anchor.WaitTimerFired, anchor.WorkerTaskFinished, anchor.LegFinished} {
		if isAlwaysWakeNudge(n) {
			t.Errorf("nudge %q should not be always-wake", n)
		}
	}
}

func TestWaitTriggerSetEmptyIsEmpty(t *testing.T) {
	set := waitTriggerSet(nil)
	if len(set) != 0 {
		t.Fatalf("empty triggers must stay empty (no DefaultCoordinatorWaitTriggers expand), got %d entries", len(set))
	}
	set = waitTriggerSet([]WaitTrigger{})
	if len(set) != 0 {
		t.Fatalf("empty slice must stay empty, got %d entries", len(set))
	}
}
