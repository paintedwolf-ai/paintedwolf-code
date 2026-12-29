package execution

import (
	"context"
	"encoding/json"
	"github.com/lycaon/lycaon/internal/promptresult"
	"log/slog"
	"time"

	"github.com/lycaon/lycaon/internal/session/store"
)

func (m *Journal) HostTurnBlocked(ctx context.Context, sessionID string) bool {
	blocked, err := m.HostTurnBlockedStatus(ctx, sessionID)
	if err != nil {
		slog.WarnContext(ctx, "read turn status for automatic continuation", "session_id", sessionID, "error", err)
		return true
	}
	return blocked
}

// HostTurnBlockedStatus reports whether the session's latest turn durably
// failed or was interrupted without a host continuation handoff, preserving
// lookup errors so recovery can retry instead of treating a read failure as stopped.
func (m *Journal) HostTurnBlockedStatus(ctx context.Context, sessionID string) (bool, error) {
	state, err := m.store.LatestTurnHeadState(ctx, sessionID)
	if err != nil {
		return false, err
	}
	return state.Status == store.TurnStatusFailed ||
		(state.Status == store.TurnStatusInterrupted && !state.ContinuationHandoff), nil
}

// RetryStoppedAt returns when the session head explicitly stopped automatic provider recovery.
func (m *Journal) RetryStoppedAt(ctx context.Context, sessionID string) (time.Time, error) {
	raw, completed, err := m.store.LatestCompletedTurnOutcome(ctx, sessionID)
	if err != nil || raw == "" {
		return time.Time{}, err
	}
	var result promptresult.Result
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		return time.Time{}, err
	}
	if detail := result.OutputTruncated; result.Outcome == promptresult.OutcomeOutputTruncated && detail != nil && detail.NoAutomaticRetry {
		return completed, nil
	}
	return time.Time{}, nil
}
