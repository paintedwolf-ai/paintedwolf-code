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
	status, err := m.store.LatestTurnStatus(ctx, sessionID)
	if err != nil {
		slog.WarnContext(ctx, "read turn status for automatic continuation", "session_id", sessionID, "error", err)
		return true
	}
	return status == store.TurnStatusFailed || status == store.TurnStatusInterrupted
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
	detail := result.OutputTruncated
	if result.Outcome == promptresult.OutcomeOutputTruncated && detail != nil &&
		(detail.NoAutomaticRetry || (detail.ToolCallTruncated && detail.ProviderID == "nativegen")) {
		// Native incomplete-tool receipts written before no_automatic_retry carried the same terminal decision.
		return completed, nil
	}
	return time.Time{}, nil
}
