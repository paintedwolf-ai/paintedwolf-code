package migrations

import (
	"context"
	"database/sql"
	_ "embed"
)

//go:embed session_output_views.sql
var sessionOutputViewsSQL []byte

// SessionOutputViews adds durable bindings from session tool occurrences to
// materialized read-only views under @output/results/<host-id>/body.{txt,json}.
func SessionOutputViews() Part {
	return Part{
		Source: sessionOutputViewsSQL,
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, string(sessionOutputViewsSQL))
			return err
		},
		Writes: func(context.Context, DBTX, uint64) (uint64, error) {
			return 1 << 20, nil
		},
	}
}
