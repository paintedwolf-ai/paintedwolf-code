package loopwake

import (
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestOutputIdleHandleValidationAndPollScheduling(t *testing.T) {
	t.Run("validateOutputIdleHandles_rejects_invalid_and_unavailable", func(t *testing.T) {
		loop := NewLoopEngine()
		// Missing handles fails with TOOL_ARGS_INVALID.
		err := validateOutputIdleHandles(loop.Subscriptions, "s1", []awaitstore.Condition{
			{Kind: string(WaitTriggerOutputIdle), IdleMS: 100},
		})
		if rej := toolrejection.AsToolReject(err); rej == nil || rej.Code != "TOOL_ARGS_INVALID" {
			t.Fatalf("missing handles err = %v, want TOOL_ARGS_INVALID", err)
		}

		// Nil OutputActivity fails with BACKGROUND_HANDLE_NOT_FOUND.
		err = validateOutputIdleHandles(loop.Subscriptions, "s1", []awaitstore.Condition{
			{Kind: string(WaitTriggerOutputIdle), Handles: []string{"h1"}, IdleMS: 100},
		})
		if rej := toolrejection.AsToolReject(err); rej == nil || rej.Code != "BACKGROUND_HANDLE_NOT_FOUND" {
			t.Fatalf("nil activity err = %v, want BACKGROUND_HANDLE_NOT_FOUND", err)
		}

		// Unknown handle fails with BACKGROUND_HANDLE_NOT_FOUND; known handle passes.
		deps := busyWaitLoopDeps()
		deps.OutputActivity = func(sessionID, handle string) (bool, bool, bool, time.Time) {
			return sessionID == "s1" && handle == "known-1", true, false, time.Time{}
		}
		loop.SetDeps(deps)

		err = validateOutputIdleHandles(loop.Subscriptions, "s1", []awaitstore.Condition{
			{Kind: string(WaitTriggerOutputIdle), Handles: []string{"missing"}, IdleMS: 100},
		})
		if rej := toolrejection.AsToolReject(err); rej == nil || rej.Code != "BACKGROUND_HANDLE_NOT_FOUND" {
			t.Fatalf("unknown handle err = %v, want BACKGROUND_HANDLE_NOT_FOUND", err)
		}
		if err := validateOutputIdleHandles(loop.Subscriptions, "s1", []awaitstore.Condition{
			{Kind: string(WaitTriggerOutputIdle), Handles: []string{"known-1"}, IdleMS: 100},
		}); err != nil {
			t.Fatalf("known handle unexpectedly rejected: %v", err)
		}
	})

	t.Run("outputIdleConditionOutcome_handles_nil_and_active_windows", func(t *testing.T) {
		var nilSubs *WaitSubscriptions
		if _, ok := nilSubs.outputIdleConditionOutcome("s1", awaitstore.Condition{Kind: string(WaitTriggerOutputIdle), Handles: []string{"h1"}, IdleMS: 100}); ok {
			t.Fatal("nil subscriptions must not report satisfied")
		}

		loop := NewLoopEngine()
		// Nil OutputActivity returns false.
		if _, ok := loop.Subscriptions.outputIdleConditionOutcome("s1", awaitstore.Condition{Kind: string(WaitTriggerOutputIdle), Handles: []string{"h1"}, IdleMS: 100}); ok {
			t.Fatal("nil OutputActivity must not report satisfied")
		}

		t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		clock := newWW03ManualClock(t0)
		loop.Subscriptions.SetClock(clock)
		deps := busyWaitLoopDeps()
		deps.OutputActivity = func(_, handle string) (bool, bool, bool, time.Time) {
			switch handle {
			case "active":
				return true, true, true, t0
			case "just-before":
				return true, true, true, t0.Add(-99 * time.Millisecond)
			case "exact":
				return true, true, true, t0.Add(-100 * time.Millisecond)
			default:
				return true, false, true, t0
			}
		}
		loop.SetDeps(deps)

		if _, ok := loop.Subscriptions.outputIdleConditionOutcome("s1", awaitstore.Condition{Kind: string(WaitTriggerOutputIdle), Handles: []string{"active"}, IdleMS: 100}); ok {
			t.Fatal("0ms elapsed must not satisfy 100ms idle window")
		}
		if _, ok := loop.Subscriptions.outputIdleConditionOutcome("s1", awaitstore.Condition{Kind: string(WaitTriggerOutputIdle), Handles: []string{"just-before"}, IdleMS: 100}); ok {
			t.Fatal("99ms elapsed must not satisfy 100ms idle window")
		}
		gotIdle, ok := loop.Subscriptions.outputIdleConditionOutcome("s1", awaitstore.Condition{Kind: string(WaitTriggerOutputIdle), Handles: []string{"exact"}, IdleMS: 100})
		if !ok || gotIdle.Outcome != "idle" {
			t.Fatalf("exact 100ms boundary outcome = (%+v, %t), want idle", gotIdle, ok)
		}
		gotEnded, ok := loop.Subscriptions.outputIdleConditionOutcome("s1", awaitstore.Condition{Kind: string(WaitTriggerOutputIdle), Handles: []string{"ended"}, IdleMS: 100})
		if !ok || gotEnded.Outcome != "ended" {
			t.Fatalf("ended outcome = (%+v, %t), want ended", gotEnded, ok)
		}

		// Advancing the controlled clock across the exact boundary transitions active from unsatisfied to idle.
		clock.Advance(99 * time.Millisecond)
		if _, ok := loop.Subscriptions.outputIdleConditionOutcome("s1", awaitstore.Condition{Kind: string(WaitTriggerOutputIdle), Handles: []string{"active"}, IdleMS: 100}); ok {
			t.Fatal("active handle at 99ms must not satisfy 100ms idle window")
		}
		clock.Advance(time.Millisecond)
		gotAfter, ok := loop.Subscriptions.outputIdleConditionOutcome("s1", awaitstore.Condition{Kind: string(WaitTriggerOutputIdle), Handles: []string{"active"}, IdleMS: 100})
		if !ok || gotAfter.Outcome != "idle" {
			t.Fatalf("active handle at 100ms outcome = (%+v, %t), want idle", gotAfter, ok)
		}
	})

	t.Run("nextOutputIdleDelay_clamps_and_selects_earliest_poll", func(t *testing.T) {
		if _, ok := nextOutputIdleDelay(nil, awaitstore.Lease{}); ok {
			t.Fatal("nil loop must return ok=false")
		}
		loop := NewLoopEngine()
		if _, ok := nextOutputIdleDelay(loop.Subscriptions, awaitstore.Lease{SessionID: "s1"}); ok {
			t.Fatal("nil OutputActivity must return ok=false")
		}

		t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		clock := newWW03ManualClock(t0)
		loop.Subscriptions.SetClock(clock)
		deps := busyWaitLoopDeps()
		deps.OutputActivity = func(_, handle string) (bool, bool, bool, time.Time) {
			switch handle {
			case "ended":
				return true, false, true, t0
			case "silent":
				return true, true, false, time.Time{}
			case "almost":
				return true, true, true, t0.Add(-98 * time.Millisecond)
			case "mid":
				return true, true, true, t0.Add(-77 * time.Millisecond)
			case "far":
				return true, true, true, t0
			default:
				return false, false, false, time.Time{}
			}
		}
		loop.SetDeps(deps)

		// Ended handle schedules min poll.
		delay, ok := nextOutputIdleDelay(loop.Subscriptions, awaitstore.Lease{
			SessionID:  "s1",
			Conditions: []awaitstore.Condition{{Kind: string(WaitTriggerOutputIdle), Handles: []string{"ended"}, IdleMS: 100}},
		})
		if !ok || delay != outputIdleMinPoll {
			t.Fatalf("ended delay = (%v, %t), want (%v, true)", delay, ok, outputIdleMinPoll)
		}

		// Silent handle schedules max poll.
		delay, ok = nextOutputIdleDelay(loop.Subscriptions, awaitstore.Lease{
			SessionID:  "s1",
			Conditions: []awaitstore.Condition{{Kind: string(WaitTriggerOutputIdle), Handles: []string{"silent"}, IdleMS: 100}},
		})
		if !ok || delay != outputIdleMaxPoll {
			t.Fatalf("silent delay = (%v, %t), want (%v, true)", delay, ok, outputIdleMaxPoll)
		}

		// Unclamped remaining delay within [minPoll, maxPoll] is returned verbatim.
		delay, ok = nextOutputIdleDelay(loop.Subscriptions, awaitstore.Lease{
			SessionID:  "s1",
			Conditions: []awaitstore.Condition{{Kind: string(WaitTriggerOutputIdle), Handles: []string{"mid"}, IdleMS: 100}},
		})
		if !ok || delay != 23*time.Millisecond {
			t.Fatalf("mid delay = (%v, %t), want (23ms, true)", delay, ok)
		}

		// Almost-idle clamps to min poll; far clamps to max poll; earliest wins.
		delay, ok = nextOutputIdleDelay(loop.Subscriptions, awaitstore.Lease{
			SessionID: "s1",
			Conditions: []awaitstore.Condition{
				{Kind: string(WaitTriggerOutputIdle), Handles: []string{"far"}, IdleMS: 5000},
				{Kind: string(WaitTriggerOutputIdle), Handles: []string{"almost"}, IdleMS: 100},
			},
		})
		if !ok || delay != outputIdleMinPoll {
			t.Fatalf("mixed delay = (%v, %t), want (%v, true)", delay, ok, outputIdleMinPoll)
		}
	})
}
