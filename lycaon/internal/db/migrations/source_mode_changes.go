package migrations

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"math"
)

//go:embed source_mode_changes.go
var sourceModeChangesImplementation []byte

// SourceModeChanges lets the source journal and file history hold permission
// changes.
func SourceModeChanges() Part {
	return Part{
		Source:        append(append(append([]byte{}, sourceModeChangesImplementation...), tableRebuildImplementation...), outsideRebuildSQL...),
		RebuildTables: true,
		Apply:         applySourceModeChanges,
		Writes:        sourceModeChangesWrites,
	}
}

func applySourceModeChanges(ctx context.Context, tx *sql.Tx) error {
	triggers, err := suspendTriggers(ctx, tx, "source_mutations", "source_history_entries")
	if err != nil {
		return err
	}
	views, err := suspendViews(ctx, tx)
	if err != nil {
		return err
	}
	for _, rebuilt := range []struct{ table, kinds string }{
		{"source_mutations", "'write', 'batch_write', 'create', 'rename', 'copy', 'delete', 'restore'"},
		{"source_history_entries", "'create', 'rename', 'move', 'copy', 'trash', 'delete'"},
	} {
		if err := rebuildTable(ctx, tx, rebuilt.table, func(tail string) (string, error) {
			return replaceOnce(tail, rebuilt.kinds, rebuilt.kinds+", 'mode'")
		}); err != nil {
			return fmt.Errorf("rebuild %s for permission changes: %w", rebuilt.table, err)
		}
	}
	return restoreSchemaObjects(ctx, tx, append(views, triggers...))
}

// Charge both rebuilt tables and their indexes.
func sourceModeChangesWrites(ctx context.Context, store DBTX, _ uint64) (uint64, error) {
	var pages uint64
	if err := store.QueryRowContext(ctx, `SELECT COALESCE(SUM(d.pgsize), 0)
		FROM dbstat d JOIN sqlite_schema s ON s.name = d.name
		WHERE s.tbl_name IN ('source_mutations', 'source_history_entries') AND s.type IN ('table', 'index')`).Scan(&pages); err != nil {
		return 0, err
	}
	if pages > (math.MaxUint64-(1<<20))/16 {
		return 0, fmt.Errorf("permission change write estimate overflows")
	}
	return 16*pages + (1 << 20), nil
}
