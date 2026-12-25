package migrations

import (
	"context"
	"database/sql"
	_ "embed"
)

//go:embed mid_turn_note_repairs.sql
var midTurnNoteRepairsSQL []byte

// MidTurnNoteRepairs adds durable storage for pending and settled citation-only
// mid-turn note repair targets.
func MidTurnNoteRepairs() Part {
	return Part{
		Source: midTurnNoteRepairsSQL,
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, string(midTurnNoteRepairsSQL))
			return err
		},
		Writes: func(context.Context, DBTX, uint64) (uint64, error) {
			return 1 << 20, nil
		},
	}
}
