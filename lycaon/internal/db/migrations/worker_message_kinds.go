package migrations

import (
	"context"
	"database/sql"
	_ "embed"
)

//go:embed worker_message_kinds.sql
var workerMessageKindsSQL []byte

// workerMessageKindsPart adds the typed coordinator rows of worker sessions, the
// coordinator's own text on each worker job, and the tool call a pending decision
// answers. Added columns rewrite no rows.
func workerMessageKindsPart() Part {
	return Part{
		Source: workerMessageKindsSQL,
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, string(workerMessageKindsSQL))
			return err
		},
		Writes: func(context.Context, DBTX, uint64) (uint64, error) { return 4096, nil },
	}
}
