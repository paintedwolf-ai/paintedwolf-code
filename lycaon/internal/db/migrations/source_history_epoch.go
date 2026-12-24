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

// SourceHistoryEpoch adds the opaque source-history epoch on projects and
// records epoch and change_class on source_effects.
func SourceHistoryEpoch() Part {
	return Part{
		Source:   sourceHistoryEpochSQL,
		Apply:    migrateSourceHistoryEpoch,
		Validate: validateSourceHistoryEpoch,
		Writes:   func(context.Context, DBTX, uint64) (uint64, error) { return 0, nil },
	}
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
