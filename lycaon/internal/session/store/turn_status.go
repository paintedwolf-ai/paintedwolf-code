package store

import (
	"context"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
)

// LatestTurnStatus reads the session turn head, including a resumed execution.
func (t *sqlTurns) LatestTurnStatus(ctx context.Context, sessionID string) (TurnStatus, error) {
	status, err := t.core.queries.GetLatestTurnStatus(ctx, strings.TrimSpace(sessionID))
	if db.IsNoRows(err) {
		return "", nil
	}
	return TurnStatus(status), err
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
