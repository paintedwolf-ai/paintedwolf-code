package migrations

import (
	"context"
	"database/sql"
	_ "embed"
)

//go:embed invocation_outcomes.sql
var invocationOutcomesSQL []byte

// InvocationOutcomes adds the private durable screened-outcome table keyed by
// invocation receipt for replay across async settlement, recovery, and export.
func InvocationOutcomes() Part {
	return Part{
		Source: invocationOutcomesSQL,
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, string(invocationOutcomesSQL))
			return err
		},
		Writes: func(context.Context, DBTX, uint64) (uint64, error) {
			return 1 << 20, nil
		},
	}
}
