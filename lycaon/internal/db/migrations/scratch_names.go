package migrations

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"github.com/lycaon/lycaon/internal/enginepaths"
)

//go:embed scratch_names.sql
var scratchNamesSQL []byte

// ScratchNames assigns the durable work-area name before the new schema opens.
func ScratchNames() Part {
	return Part{Source: scratchNamesSQL, Apply: assignScratchNames, Writes: sessionModeWrites}
}

func assignScratchNames(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, string(scratchNamesSQL)); err != nil {
		return err
	}
	ids, err := scratchNameBatch(ctx, tx, nil)
	for len(ids) > 0 && err == nil {
		for _, id := range ids {
			if err := backfillScratchName(ctx, tx, id); err != nil {
				return err
			}
		}
		last := ids[len(ids)-1]
		ids, err = scratchNameBatch(ctx, tx, &last)
	}
	return err
}

func scratchNameBatch(ctx context.Context, tx *sql.Tx, after *string) ([]string, error) {
	const page = 256
	query := "SELECT id FROM sessions ORDER BY id LIMIT ?"
	args := []any{page}
	if after != nil {
		query = "SELECT id FROM sessions WHERE id > ? ORDER BY id LIMIT ?"
		args = []any{*after, page}
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	ids := make([]string, 0, page)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func backfillScratchName(ctx context.Context, tx *sql.Tx, id string) error {
	for range enginepaths.ScratchNameAttempts {
		name := enginepaths.NewScratchName()
		res, err := tx.ExecContext(ctx, `UPDATE sessions SET scratch_name = ?
WHERE id = ? AND NOT EXISTS (SELECT 1 FROM sessions WHERE scratch_name = ? AND scratch_name != '')`, name, id, name)
		if err != nil {
			return err
		}
		rows, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if rows == 1 {
			return nil
		}
	}
	return fmt.Errorf("assign unique scratch name for session %q", id)
}
