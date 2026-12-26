package migrations

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// suspendViews also suspends triggers that read the views. SQLite reparses
// trigger bodies on ALTER TABLE, even when rebuilding an unrelated table.
// Restore the views before their dependent triggers.
func suspendViews(ctx context.Context, tx *sql.Tx) ([]string, error) {
	triggers, err := suspendSchemaObjects(ctx, tx, `SELECT t.name,t.sql FROM sqlite_master t
 WHERE t.type='trigger' AND t.sql IS NOT NULL AND EXISTS(
 SELECT 1 FROM sqlite_master v WHERE v.type='view' AND instr(lower(t.sql),lower(v.name))>0)
 ORDER BY t.rowid`, "TRIGGER", nil)
	if err != nil {
		return nil, err
	}
	views, err := suspendSchemaObjects(ctx, tx, `SELECT name,sql FROM sqlite_master WHERE type='view' AND sql IS NOT NULL ORDER BY rowid`, "VIEW", nil)
	if err != nil {
		return nil, err
	}
	return append(views, triggers...), nil
}

// suspendTriggers drops the triggers whose definitions name any of tables.
func suspendTriggers(ctx context.Context, tx *sql.Tx, tables ...string) ([]string, error) {
	return suspendSchemaObjects(ctx, tx, `SELECT name,sql FROM sqlite_master WHERE type='trigger' AND sql IS NOT NULL ORDER BY name`, "TRIGGER", func(definition string) bool {
		for _, table := range tables {
			if strings.Contains(definition, table) {
				return true
			}
		}
		return false
	})
}

func suspendSchemaObjects(ctx context.Context, tx *sql.Tx, query, kind string, keep func(string) bool) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	type object struct{ name, definition string }
	var objects []object
	for rows.Next() {
		var item object
		if err := rows.Scan(&item.name, &item.definition); err != nil {
			return nil, err
		}
		if keep == nil || keep(item.definition) {
			objects = append(objects, item)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	definitions := make([]string, 0, len(objects))
	for _, item := range objects {
		if _, err := tx.ExecContext(ctx, `DROP `+kind+` "`+strings.ReplaceAll(item.name, `"`, `""`)+`"`); err != nil {
			return nil, err
		}
		definitions = append(definitions, item.definition)
	}
	return definitions, nil
}

func restoreSchemaObjects(ctx context.Context, tx *sql.Tx, definitions []string) error {
	for _, definition := range definitions {
		if _, err := tx.ExecContext(ctx, definition); err != nil {
			return fmt.Errorf("restore schema object: %w", err)
		}
	}
	return nil
}

// rebuildTable recreates table from its stored definition after edit rewrites
// the column list, keeping every row and index.
func rebuildTable(ctx context.Context, tx *sql.Tx, table string, edit func(tail string) (string, error)) error {
	var ddl string
	if err := tx.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&ddl); err != nil {
		return err
	}
	open := strings.IndexByte(ddl, '(')
	if open < 0 {
		return fmt.Errorf("%s has no definition", table)
	}
	tail, err := edit(ddl[open:])
	if err != nil {
		return err
	}
	indexes, err := tableIndexes(ctx, tx, table)
	if err != nil {
		return err
	}
	statement := fmt.Sprintf(string(outsideRebuildSQL), table+"_rebuild", table, tail)
	if _, err := tx.ExecContext(ctx, statement); err != nil {
		return err
	}
	return restoreSchemaObjects(ctx, tx, indexes)
}

// replaceOnce rewrites the single expected occurrence of old in a definition.
func replaceOnce(definition, old, replacement string) (string, error) {
	if strings.Count(definition, old) != 1 {
		return "", fmt.Errorf("definition differs from its expected shape at %q", old)
	}
	return strings.Replace(definition, old, replacement, 1), nil
}

// rebuildTableWithBackfill recreates table from its stored definition using
// rebuildSQL after edit rewrites the column list, suspending and restoring
// dependent triggers, views, and indexes.
func rebuildTableWithBackfill(
	ctx context.Context,
	tx *sql.Tx,
	table string,
	rebuildSQL []byte,
	backfill string,
	edit func(tail string) (string, error),
) error {
	var ddl string
	if err := tx.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&ddl); err != nil {
		return err
	}
	open := strings.IndexByte(ddl, '(')
	if open < 0 {
		return fmt.Errorf("%s has no definition", table)
	}
	tail, err := edit(ddl[open:])
	if err != nil {
		return err
	}
	columns, err := tableColumns(ctx, tx, table)
	if err != nil {
		return err
	}
	triggers, err := suspendTriggers(ctx, tx, table)
	if err != nil {
		return err
	}
	views, err := suspendViews(ctx, tx)
	if err != nil {
		return err
	}
	indexes, err := tableIndexes(ctx, tx, table)
	if err != nil {
		return err
	}
	statement := fmt.Sprintf(string(rebuildSQL), table+"_rebuild", table, tail, strings.Join(columns, ", "), backfill)
	if _, err := tx.ExecContext(ctx, statement); err != nil {
		return fmt.Errorf("rebuild %s: %w", table, err)
	}
	return restoreSchemaObjects(ctx, tx, append(append(indexes, views...), triggers...))
}

func tableColumns(ctx context.Context, tx *sql.Tx, table string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT name FROM pragma_table_info(?) ORDER BY cid`, table)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var columns []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		columns = append(columns, `"`+strings.ReplaceAll(name, `"`, `""`)+`"`)
	}
	return columns, errors.Join(rows.Err(), rows.Close())
}

func tableIndexes(ctx context.Context, tx *sql.Tx, table string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT sql FROM sqlite_master WHERE tbl_name=? AND type='index' AND sql IS NOT NULL ORDER BY name`, table)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var indexes []string
	for rows.Next() {
		var definition string
		if err := rows.Scan(&definition); err != nil {
			return nil, err
		}
		indexes = append(indexes, definition)
	}
	return indexes, errors.Join(rows.Err(), rows.Close())
}
