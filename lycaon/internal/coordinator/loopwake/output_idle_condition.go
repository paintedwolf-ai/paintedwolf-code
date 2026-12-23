package loopwake

import (
	"strings"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

const (
	outputIdleMinPoll = 5 * time.Millisecond
	outputIdleMaxPoll = 50 * time.Millisecond
)

func validateOutputIdleHandles(loop *WaitSubscriptions, sessionID string, conditions []awaitstore.Condition) error {
	activity := loop.loopDeps().OutputActivity
	for _, cond := range conditions {
		if cond.Kind != string(WaitTriggerOutputIdle) {
			continue
		}
		if len(cond.Handles) != 1 {
			return &toolrejection.ToolReject{
				Code: policycode.ToolArgsInvalid,
				Data: map[string]any{"tool": "wait", "field": "conditions", "reason": "output_idle requires handles with exactly 1 handle"},
			}
		}
		handle := strings.TrimSpace(cond.Handles[0])
		if activity == nil {
			return &toolrejection.ToolReject{
				Code: policycode.BackgroundHandleNotFound,
				Data: map[string]any{"tool": "wait", "handle": handle},
			}
		}
		known, _, _, _ := activity(sessionID, handle)
		if !known {
			return &toolrejection.ToolReject{
				Code: policycode.BackgroundHandleNotFound,
				Data: map[string]any{"tool": "wait", "handle": handle},
			}
		}
	}
	return nil
}

func (l *WaitSubscriptions) firstSatisfiedOutputIdle(sessionID string, conditions []awaitstore.Condition) (awaitstore.Condition, bool) {
	for _, cond := range conditions {
		if cond.Kind != string(WaitTriggerOutputIdle) || len(cond.Handles) != 1 {
			continue
		}
		if winner, ok := l.outputIdleConditionOutcome(sessionID, cond); ok {
			return winner, true
		}
	}
	return awaitstore.Condition{}, false
}

func (l *WaitSubscriptions) outputIdleConditionOutcome(sessionID string, cond awaitstore.Condition) (awaitstore.Condition, bool) {
	if l == nil || len(cond.Handles) != 1 || cond.IdleMS < minOutputIdleMS {
		return awaitstore.Condition{}, false
	}
	activity := l.loopDeps().OutputActivity
	if activity == nil {
		return awaitstore.Condition{}, false
	}
	handle := strings.TrimSpace(cond.Handles[0])
	known, running, hasOutput, lastActivity := activity(sessionID, handle)
	if !known {
		// Disappearance after admission (restart, prune, close, or disposal)
		// never certifies a clean exit or idle interval.
		return awaitstore.Condition{
			Kind:    string(WaitTriggerOutputIdle),
			Outcome: "unavailable",
			Handle:  handle,
			Handles: []string{handle},
			IdleMS:  cond.IdleMS,
		}, true
	}
	if !running {
		return awaitstore.Condition{
			Kind:    string(WaitTriggerOutputIdle),
			Outcome: "ended",
			Handle:  handle,
			Handles: []string{handle},
			IdleMS:  cond.IdleMS,
		}, true
	}
	if !hasOutput || lastActivity.IsZero() {
		return awaitstore.Condition{}, false
	}
	idleWindow := time.Duration(cond.IdleMS) * time.Millisecond
	if l.clock().Now().Sub(lastActivity) >= idleWindow {
		return awaitstore.Condition{
			Kind:    string(WaitTriggerOutputIdle),
			Outcome: "idle",
			Handle:  handle,
			Handles: []string{handle},
			IdleMS:  cond.IdleMS,
		}, true
	}
	return awaitstore.Condition{}, false
}

func nextOutputIdleDelay(loop *WaitSubscriptions, lease awaitstore.Lease) (time.Duration, bool) {
	if loop == nil {
		return 0, false
	}
	activity := loop.loopDeps().OutputActivity
	if activity == nil {
		return 0, false
	}
	now := loop.clock().Now()
	var best time.Duration
	found := false
	for _, cond := range lease.Conditions {
		if cond.Kind != string(WaitTriggerOutputIdle) || len(cond.Handles) != 1 {
			continue
		}
		handle := strings.TrimSpace(cond.Handles[0])
		known, running, hasOutput, lastActivity := activity(lease.SessionID, handle)
		var next time.Duration
		switch {
		case !known || !running:
			next = outputIdleMinPoll
		case !hasOutput || lastActivity.IsZero():
			next = outputIdleMaxPoll
		default:
			remain := time.Duration(cond.IdleMS)*time.Millisecond - now.Sub(lastActivity)
			if remain < outputIdleMinPoll {
				remain = outputIdleMinPoll
			}
			if remain > outputIdleMaxPoll {
				remain = outputIdleMaxPoll
			}
			next = remain
		}
		if !found || next < best {
			best = next
			found = true
		}
	}
	return best, found
}
