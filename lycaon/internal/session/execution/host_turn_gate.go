package execution

import (
	"context"
	"encoding/json"
	"github.com/lycaon/lycaon/internal/promptresult"
	"log/slog"
	"time"

	"github.com/lycaon/lycaon/internal/session/store"
)

// HostTurnBlocked reports a session whose last turn leaves the next step to the
// person. A host turn the app's own exit interrupted does not.
func (m *Journal) HostTurnBlocked(ctx context.Context, sessionID string) bool {
	blocked, err := m.HostTurnBlockedStatus(ctx, sessionID)
	if err != nil {
		slog.WarnContext(ctx, "read turn status for automatic continuation", "session_id", sessionID, "error", err)
		return true
	}
	return blocked
}

// HostTurnBlockedStatus is HostTurnBlocked with its lookup errors, so recovery
// can retry instead of treating a transient read failure as stopped.
func (m *Journal) HostTurnBlockedStatus(ctx context.Context, sessionID string) (bool, error) {
	last, err := m.store.LatestTurnState(ctx, sessionID)
	if err != nil {
		return false, err
	}
	switch last.Status {
	case store.TurnStatusFailed:
		return true, nil
	case store.TurnStatusInterrupted:
		head, headErr := m.store.LatestTurnHeadState(ctx, sessionID)
		if headErr != nil {
			return false, headErr
		}
		if head.ContinuationHandoff {
			return false, nil
		}
		return last.Origin == store.TurnOriginUser || last.StoppedBy != store.TurnStopAppExit, nil
	case store.TurnStatusRunning, store.TurnStatusRecovering, store.TurnStatusComplete:
	}
	return false, nil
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
