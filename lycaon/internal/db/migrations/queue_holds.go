package migrations

import (
	"context"
	"database/sql"
	_ "embed"
)

//go:embed queue_holds.sql
var queueHoldsSQL []byte

// QueueHolds adds the queues that wait for the person.
func QueueHolds() Part {
	return Part{
		Source: queueHoldsSQL,
		Writes: func(context.Context, DBTX, uint64) (uint64, error) { return 4096, nil },
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, string(queueHoldsSQL))
			return err
		},
	}
}
