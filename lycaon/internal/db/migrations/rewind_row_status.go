package migrations

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
)

//go:embed rewind_row_status.go
var rewindRowStatusImplementation []byte

const (
	rewindStatusReleased = "status IN ('prepared', 'applying', 'files_applied', 'committed', 'rolled_back', 'diverged')"
	rewindStatusDeclared = "status IN ('prepared', 'committed', 'rolled_back', 'diverged')"
)

// RewindRowStatus leaves the direction of an open rewind to its journal: a row that repeated the
// journal's phase becomes one that is only not committed yet.
func RewindRowStatus() Part {
	return Part{
		Source:        append(append(append([]byte{}, rewindRowStatusImplementation...), tableRebuildImplementation...), outsideRebuildSQL...),
		RebuildTables: true,
		Writes:        rewindRowStatusWrites,
		Apply:         applyRewindRowStatus,
	}
}

func applyRewindRowStatus(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `UPDATE rewind_operations SET status='prepared' WHERE status IN ('applying','files_applied')`); err != nil {
		return err
	}
	triggers, err := suspendTriggers(ctx, tx, "rewind_operations")
	if err != nil {
		return err
	}
	views, err := suspendViews(ctx, tx)
	if err != nil {
		return err
	}
	if err := rebuildTable(ctx, tx, "rewind_operations", func(tail string) (string, error) {
		return replaceOnce(tail, rewindStatusReleased, rewindStatusDeclared)
	}); err != nil {
		return fmt.Errorf("rebuild rewind operations: %w", err)
	}
	return restoreSchemaObjects(ctx, tx, append(views, triggers...))
}

func rewindRowStatusWrites(ctx context.Context, store DBTX, _ uint64) (uint64, error) {
	var bytes uint64
	if err := store.QueryRowContext(ctx, `SELECT COALESCE(SUM(d.pgsize), 0)
		FROM dbstat d JOIN sqlite_schema s ON s.name = d.name
		WHERE s.tbl_name = 'rewind_operations' AND s.type IN ('table', 'index')`).Scan(&bytes); err != nil {
		return 0, err
	}
	return storageSum(bytes, bytes, bytes, 1<<20)
}
