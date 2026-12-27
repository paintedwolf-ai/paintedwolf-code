package migrations

import (
	"context"
	"database/sql"
	_ "embed"
)

//go:embed workflow_paused_child_id.sql
var workflowPausedChildIDSQL []byte

// WorkflowPausedChildID backfills child_run.id in vars_json for legacy 1.0.2
// parents paused on a child workflow so runtime recovery has a single shape.
func WorkflowPausedChildID() Part {
	return Part{
		Source: workflowPausedChildIDSQL,
		Writes: func(context.Context, DBTX, uint64) (uint64, error) { return recoveryStorageWriteBytes, nil },
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, string(workflowPausedChildIDSQL))
			return err
		},
	}
}
