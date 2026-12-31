package migrations

import (
	"context"
	"database/sql"
	_ "embed"
)

//go:embed workflow_paused_child_id.sql
var workflowPausedChildIDSQL []byte

// workflowPausedChildRowBytes covers the added child_run.id JSON field and
// page-split headroom for each rewritten paused parent run.
const workflowPausedChildRowBytes = 256

// WorkflowPausedChildID backfills child_run.id in vars_json for legacy 1.0.2
// parents paused on a child workflow so runtime recovery has a single shape.
func WorkflowPausedChildID() Part {
	return Part{
		Source: workflowPausedChildIDSQL,
		Writes: workflowPausedChildIDWrites,
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, string(workflowPausedChildIDSQL))
			return err
		},
	}
}

func workflowPausedChildIDWrites(ctx context.Context, store DBTX, _ uint64) (uint64, error) {
	var runPages, pausedParents uint64
	if err := store.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(d.pgsize), 0)
		FROM dbstat d JOIN sqlite_schema s ON s.name = d.name
		WHERE s.tbl_name = 'workflow_runs'`).Scan(&runPages); err != nil {
		return 0, err
	}
	if err := store.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM workflow_runs
		WHERE status = 'paused_on_child'
		  AND trim(COALESCE(json_extract(NULLIF(trim(vars_json), ''), '$.child_run.id'), '')) = ''
		  AND EXISTS (SELECT 1 FROM workflow_runs AS c WHERE c.parent_run_id = workflow_runs.id)`).Scan(&pausedParents); err != nil {
		return 0, err
	}
	return storageSum(
		runPages, runPages,
		pausedParents*workflowPausedChildRowBytes,
		pausedParents*workflowPausedChildRowBytes,
		recoveryStorageWriteBytes,
	)
}
