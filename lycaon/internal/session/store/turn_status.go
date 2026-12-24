package store

import (
	"context"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
)

// TurnState is where the session's latest turn stands.
type TurnState struct {
	Status    TurnStatus
	Origin    TurnOrigin
	StoppedBy TurnStop
}

// LatestTurnState reads the session turn head, including a resumed execution.
func (t *sqlTurns) LatestTurnState(ctx context.Context, sessionID string) (TurnState, error) {
	row, err := t.core.queries.GetLatestTurnState(ctx, strings.TrimSpace(sessionID))
	if db.IsNoRows(err) {
		return TurnState{}, nil
	}
	return TurnState{
		Status: TurnStatus(row.Status), Origin: TurnOrigin(row.Origin), StoppedBy: TurnStop(row.StoppedBy),
	}, err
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
