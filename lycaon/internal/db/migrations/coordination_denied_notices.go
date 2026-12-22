package migrations

import (
	"context"
	"database/sql"
	_ "embed"
)

//go:embed coordination_denied_notices.sql
var coordinationDeniedNoticesSQL []byte

// CoordinationDeniedNotices adds durable per-session coordination-denied notice state.
func CoordinationDeniedNotices() Part {
	return Part{
		Source: coordinationDeniedNoticesSQL,
		Writes: func(context.Context, DBTX, uint64) (uint64, error) { return 4096, nil },
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, string(coordinationDeniedNoticesSQL))
			return err
		},
	}
}
