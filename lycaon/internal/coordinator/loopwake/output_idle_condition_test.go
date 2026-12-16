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

		now := time.Now()
		deps := busyWaitLoopDeps()
		deps.OutputActivity = func(_, handle string) (bool, bool, bool, time.Time) {
			switch handle {
			case "recent":
				return true, true, true, now
			case "idle":
				return true, true, true, now.Add(-500 * time.Millisecond)
			default:
				return true, false, true, now.Add(-500 * time.Millisecond)
			}
		}
		loop.SetDeps(deps)

		if _, ok := loop.Subscriptions.outputIdleConditionOutcome("s1", awaitstore.Condition{Kind: string(WaitTriggerOutputIdle), Handles: []string{"recent"}, IdleMS: 5000}); ok {
			t.Fatal("recent output within idle window must not satisfy yet")
		}
		gotIdle, ok := loop.Subscriptions.outputIdleConditionOutcome("s1", awaitstore.Condition{Kind: string(WaitTriggerOutputIdle), Handles: []string{"idle"}, IdleMS: 100})
		if !ok || gotIdle.Outcome != "idle" {
			t.Fatalf("idle outcome = (%+v, %t), want idle", gotIdle, ok)
		}
		gotEnded, ok := loop.Subscriptions.outputIdleConditionOutcome("s1", awaitstore.Condition{Kind: string(WaitTriggerOutputIdle), Handles: []string{"ended"}, IdleMS: 100})
		if !ok || gotEnded.Outcome != "ended" {
			t.Fatalf("ended outcome = (%+v, %t), want ended", gotEnded, ok)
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

		now := time.Now()
		deps := busyWaitLoopDeps()
		deps.OutputActivity = func(_, handle string) (bool, bool, bool, time.Time) {
			switch handle {
			case "ended":
				return true, false, true, now
			case "silent":
				return true, true, false, time.Time{}
			case "almost":
				return true, true, true, now.Add(-98 * time.Millisecond)
			case "far":
				return true, true, true, now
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
