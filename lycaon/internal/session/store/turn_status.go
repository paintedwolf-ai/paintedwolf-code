package store

import (
	"context"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
)

// LatestTurnHeadState reads the session turn head status and whether a host
// interruption explicitly authorized automatic continuation.
func (t *sqlTurns) LatestTurnHeadState(ctx context.Context, sessionID string) (TurnHeadState, error) {
	row, err := t.core.queries.GetLatestTurnHeadState(ctx, strings.TrimSpace(sessionID))
	if db.IsNoRows(err) {
		return TurnHeadState{}, nil
	}
	if err != nil {
		return TurnHeadState{}, err
	}
	return TurnHeadState{
		Status:              TurnStatus(row.Status),
		ContinuationHandoff: row.ContinuationHandoff != 0,
	}, nil
}

// LatestTurnStatus reads the session turn head, including a resumed execution.
func (t *sqlTurns) LatestTurnStatus(ctx context.Context, sessionID string) (TurnStatus, error) {
	state, err := t.LatestTurnHeadState(ctx, sessionID)
	if err != nil {
		return "", err
	}
	return state.Status, nil
}

// ClearContinuationHandoff revokes any continuation handoff on the session's
// current turn head so a subsequent person stop survives restarts.
func (t *sqlTurns) ClearContinuationHandoff(ctx context.Context, sessionID string) error {
	return t.core.queries.ClearSessionHeadContinuationHandoff(ctx, strings.TrimSpace(sessionID))
}

// LatestCompletedTurnOutcome reads only the current head. A newly started turn supersedes the old result.
func (t *sqlTurns) LatestCompletedTurnOutcome(ctx context.Context, sessionID string) (string, time.Time, error) {
	row, err := t.core.queries.GetLatestCompletedTurnOutcome(ctx, strings.TrimSpace(sessionID))
	if db.IsNoRows(err) {
		return "", time.Time{}, nil
	}
	if err != nil {
		return "", time.Time{}, err
	}
	completed, err := db.ParseTime(row.CompletedAt.String)
	return row.ResultJson.String, completed, err
}
