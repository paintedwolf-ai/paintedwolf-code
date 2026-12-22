package migrations

import (
	"context"
	"database/sql"
	_ "embed"
)

//go:embed question_ledgers.sql
var questionLedgersSQL []byte

// QuestionLedgers adds the durable event log, decision transition log, and
// transactional presentation arbitration tables.
func QuestionLedgers() Part {
	return Part{
		Source: questionLedgersSQL,
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, string(questionLedgersSQL))
			return err
		},
		Writes: func(context.Context, DBTX, uint64) (uint64, error) {
			return 1 << 20, nil
		},
	}
}
