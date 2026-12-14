package loopwake

import (
	"log/slog"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
)

const loopLogComponent = "coordinator_loop"

type sleepLogFields struct {
	origin     TurnOrigin
	holdOwner  SleepMover
	holdKind   SleepHoldKind
	trigger    string
	leaseID    string
	turnID     string
	toolCallID string
	reason     string
	until      time.Time
}

func loopLogSleep(sessionID, action, reason string, until time.Time) {
	loopLogSleepDecision(sessionID, action, sleepLogFields{reason: reason, until: until})
}

func loopLogSleepDecision(sessionID, action string, f sleepLogFields) {
	attrs := []any{
		"component", loopLogComponent,
		"session_id", sessionID,
		"action", action,
		"reason", f.reason,
	}
	if f.origin != "" {
		attrs = append(attrs, "origin", string(f.origin))
	}
	if f.holdOwner != "" {
		attrs = append(attrs, "hold_owner", string(f.holdOwner))
	}
	if f.holdKind != "" {
		attrs = append(attrs, "hold_kind", string(f.holdKind))
	}
	if f.trigger != "" {
		attrs = append(attrs, "trigger", f.trigger)
	}
	if f.leaseID != "" {
		attrs = append(attrs, "lease_id", f.leaseID)
	}
	if f.turnID != "" {
		attrs = append(attrs, "turn_id", f.turnID)
	}
	if f.toolCallID != "" {
		attrs = append(attrs, "tool_call_id", f.toolCallID)
	}
	if !f.until.IsZero() {
		attrs = append(attrs, "until", f.until.UTC().Format(time.RFC3339))
	}
	slog.Debug("loop sleep", attrs...)
}

func loopLogBudget(sessionID, runID string, consumed, max int, allowed bool) {
	slog.Debug("loop budget",
		"component", loopLogComponent,
		"session_id", sessionID,
		"run_id", runID,
		"consumed", consumed,
		"max", max,
		"allowed", allowed,
	)
}

func loopLogRunPrompt(sessionID string, wake anchor.ID) {
	slog.Debug("loop run prompt",
		"component", loopLogComponent,
		"session_id", sessionID,
		"wake", string(wake),
	)
}
