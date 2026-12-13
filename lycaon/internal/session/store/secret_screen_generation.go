package store

import (
	"context"
	"math"

	"github.com/lycaon/lycaon/internal/db"
)

// storedGeneration narrows the revision to the column's type. Saturating keeps
// the comparison ordered; wrapping would stamp below every row already written.
func storedGeneration(generation uint64) int64 {
	if generation > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(generation)
}

// SessionTreeIDs returns the root and every descendant session. Secret evidence
// is keyed to a tree, so tree-scoped work resolves membership here.
func (sg *sqlSessions) SessionTreeIDs(ctx context.Context, rootSessionID string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return sg.core.queries.ListSessionTreeIDs(ctx, rootSessionID)
}

// MessageIDsBelowScreenGeneration returns rows last screened before generation.
func (sg *sqlTranscript) MessageIDsBelowScreenGeneration(ctx context.Context, sessionID string, generation uint64) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return sg.core.queries.ListMessageIDsBelowScreenGeneration(ctx, db.ListMessageIDsBelowScreenGenerationParams{
		SessionID:              sessionID,
		SecretScreenGeneration: storedGeneration(generation),
	})
}

// MaxMessageScreenGenerationInTree returns the highest tree revision stamp. A
// sweep works above it, so the sequence keeps rising across restarts of the
// in-memory revision counter.
func (sg *sqlTranscript) MaxMessageScreenGenerationInTree(ctx context.Context, rootSessionID string) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	stamped, err := sg.core.queries.MaxMessageScreenGenerationInTree(ctx, rootSessionID)
	if err != nil {
		return 0, err
	}
	if stamped < 0 {
		return 0, nil
	}
	return uint64(stamped), nil
}

// StampMessageScreenGeneration records the revision a row was screened at and
// advances the row's transcript mutation clock transactionally so lower-generation
// updates on earlier rows are never masked by a higher session-wide MAX generation.
func (sg *sqlTranscript) StampMessageScreenGeneration(ctx context.Context, sessionID, messageID string, generation uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	core := sg.core
	unlock := core.lockMutation(sessionID)
	defer unlock()
	tx, err := core.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	qtx := core.queries.WithTx(tx)
	if err := qtx.StampMessageScreenGeneration(ctx, db.StampMessageScreenGenerationParams{
		SecretScreenGeneration: storedGeneration(generation),
		SessionID:              sessionID,
		ID:                     messageID,
	}); err != nil {
		return err
	}
	seq, err := nextTranscriptSeq(ctx, qtx, sessionID)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE messages SET seq = ? WHERE session_id = ? AND id = ?`,
		seq, sessionID, messageID,
	); err != nil {
		return err
	}
	return tx.Commit()
}
