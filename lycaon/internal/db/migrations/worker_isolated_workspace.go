package migrations

import (
	"context"
	"database/sql"
	_ "embed"
)

//go:embed worker_isolated_workspace.sql
var workerIsolatedWorkspaceSQL []byte

// WorkerIsolatedWorkspace records at admission whether a job requires its own
// isolated workspace view at claim time.
func WorkerIsolatedWorkspace() Part {
	// The added column uses a constant default and leaves existing rows in place.
	return Part{
		Source: workerIsolatedWorkspaceSQL,
		Writes: func(context.Context, DBTX, uint64) (uint64, error) { return 0, nil },
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, string(workerIsolatedWorkspaceSQL))
			return err
		},
	}
}
