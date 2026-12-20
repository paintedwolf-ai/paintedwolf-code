// Package completioncues persists the per-session completion-cue delivery
// bits the coordinator's completion-cue tracker owns. It is a single-table
// repository with no transaction shared with the session store.
package completioncues

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/completioncue"
	"github.com/lycaon/lycaon/internal/db"
)

// Store implements completioncue.Store over the session database.
type Store struct{ queries *db.Queries }

var _ completioncue.Store = (*Store)(nil)

// New returns the completion-cue store for database.
func New(database db.DBTX) *Store {
	return &Store{queries: db.New(database)}
}

// GetCompletionCueState returns the delivered bits, or the zero state when none are stored.
func (s *Store) GetCompletionCueState(ctx context.Context, sessionID string) (completioncue.DeliveredState, error) {
	if err := ctx.Err(); err != nil {
		return completioncue.DeliveredState{}, err
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return completioncue.DeliveredState{}, nil
	}
	row, err := s.queries.GetCoordinatorCompletionCue(ctx, sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return completioncue.DeliveredState{}, nil
	}
	if err != nil {
		return completioncue.DeliveredState{}, err
	}
	return completioncue.DeliveredState{
		IntentID:           row.IntentID,
		OutcomeDelivered:   row.OutcomeDelivered != 0,
		FinalItemDelivered: row.FinalItemDelivered != 0,
	}, nil
}

// SaveCompletionCueState replaces the session's delivered bits.
func (s *Store) SaveCompletionCueState(ctx context.Context, sessionID string, state completioncue.DeliveredState) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	var outcome, finalItem int64
	if state.OutcomeDelivered {
		outcome = 1
	}
	if state.FinalItemDelivered {
		finalItem = 1
	}
	return s.queries.UpsertCoordinatorCompletionCue(ctx, db.UpsertCoordinatorCompletionCueParams{
		SessionID:          sessionID,
		IntentID:           strings.TrimSpace(state.IntentID),
		OutcomeDelivered:   outcome,
		FinalItemDelivered: finalItem,
	})
}
