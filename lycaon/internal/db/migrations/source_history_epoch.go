package migrations

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"

	"github.com/google/uuid"
)

//go:embed source_history_epoch.sql
var sourceHistoryEpochSQL []byte

//go:embed source_history_epoch.go
var sourceHistoryEpochImplementation []byte

// SourceHistoryEpoch adds the opaque source-history epoch on projects and
// records epoch and change_class on source_effects.
func SourceHistoryEpoch() Part {
	return Part{
		Source:   append(append([]byte(nil), sourceHistoryEpochSQL...), sourceHistoryEpochImplementation...),
		Apply:    migrateSourceHistoryEpoch,
		Validate: validateSourceHistoryEpoch,
		Writes:   sourceHistoryEpochWrites,
	}
}

// sourceHistoryEpochColumnBytes is the most an epoch and a change class add to
// one row, with room for the pages that split to hold them.
const sourceHistoryEpochColumnBytes = 128

// sourceHistoryEpochWrites bounds the two passes over every recorded effect,
// each with the page images its rows had before, and the rebuilt index.
func sourceHistoryEpochWrites(ctx context.Context, store DBTX, _ uint64) (uint64, error) {
	var pages, rows uint64
	if err := store.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(d.pgsize), 0)
		FROM dbstat d JOIN sqlite_schema s ON s.name = d.name
		WHERE s.tbl_name IN ('source_effects', 'projects')`).Scan(&pages); err != nil {
		return 0, err
	}
	if err := store.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM source_effects) + (SELECT COUNT(*) FROM projects)`).Scan(&rows); err != nil {
		return 0, err
	}
	const passes = 3
	return storageSum(passes*pages, passes*rows*sourceHistoryEpochColumnBytes, recoveryStorageWriteBytes)
}

func migrateSourceHistoryEpoch(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, string(sourceHistoryEpochSQL)); err != nil {
		return err
	}
	projectIDs, err := projectsWithoutEpoch(ctx, tx)
	if err != nil {
		return err
	}
	for _, id := range projectIDs {
		// Derived from the project, so every way of rebuilding a store agrees.
		epoch := uuid.NewSHA1(uuid.NameSpaceOID, []byte(id)).String()
		if _, err := tx.ExecContext(ctx, `UPDATE projects SET source_history_epoch = ? WHERE id = ?`, epoch, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE source_effects SET epoch = ? WHERE project_id = ? AND epoch = ''`, epoch, id); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE source_effects
		SET change_class = CASE
			WHEN entry_kind = 'link' AND op = 'write' THEN 'symlink_replace'
			WHEN op = 'create' THEN 'create'
			WHEN op = 'delete' THEN 'delete'
			WHEN op = 'rename' THEN 'rename'
			ELSE 'edit'
		END
		WHERE change_class = ''
	`); err != nil {
		return err
	}
	return nil
}

func projectsWithoutEpoch(ctx context.Context, tx *sql.Tx) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM projects WHERE source_history_epoch = ''`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func validateSourceHistoryEpoch(ctx context.Context, tx *sql.Tx) error {
	var missing int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM projects WHERE source_history_epoch = ''`).Scan(&missing); err != nil {
		return err
	}
	if missing > 0 {
		return fmt.Errorf("source_history_epoch backfill left %d projects without an epoch", missing)
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM source_effects WHERE epoch = '' OR change_class = ''`).Scan(&missing); err != nil {
		return err
	}
	if missing > 0 {
		return fmt.Errorf("source_effects backfill left %d rows without epoch or change_class", missing)
	}
	return nil
}
