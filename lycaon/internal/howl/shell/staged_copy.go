package shell

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"modernc.org/sqlite"
	lib "modernc.org/sqlite/lib"
)

func copyValues(ctx context.Context, from, to *sql.Conn, name, target string) error {
	if err := wide([]*sql.Conn{from, to}, func() error { return copyRows(ctx, from, to, name, target) }); err != nil {
		return err
	}
	var seq bool
	if err := from.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE name='sqlite_sequence')").Scan(&seq); err != nil {
		return err
	}
	if seq {
		var n int64
		err := from.QueryRowContext(ctx, "SELECT seq FROM main.sqlite_sequence WHERE name=?", name).Scan(&n)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := to.ExecContext(ctx, "DELETE FROM main.sqlite_sequence WHERE name=?", target); err != nil {
			return err
		}
		_, err = to.ExecContext(ctx, "INSERT INTO main.sqlite_sequence VALUES(?,?)", target, n)
		return err
	}
	return nil
}

func copyRows(ctx context.Context, from, to *sql.Conn, name, target string) error {
	columns, err := storedColumns(ctx, from, name)
	if err != nil {
		return err
	}
	names := columns.all()
	relation := "main." + quote(name)
	// Unary plus preserves SQLite storage classes and suppresses driver-side
	// DATE, BOOLEAN and TIMESTAMP conversions.
	// #nosec G202 -- quote escapes the table. storedColumns quotes names or supplies fixed rowid aliases.
	rows, err := from.QueryContext(ctx, "SELECT +"+strings.Join(names, ",+")+" FROM "+relation)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	// #nosec G202 -- quote and storedColumns supply safe identifiers. All inserted values are bound.
	insert, err := to.PrepareContext(ctx, "INSERT INTO main."+quote(target)+"("+strings.Join(names, ",")+") VALUES("+strings.TrimSuffix(strings.Repeat("?,", len(names)), ",")+")")
	if err != nil {
		return err
	}
	defer func() { _ = insert.Close() }()
	args, dest := make([]any, len(names)), make([]any, len(names))
	for i := range args {
		dest[i] = &args[i]
	}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		if _, err := insert.ExecContext(ctx, args...); err != nil {
			return err
		}
	}
	return errors.Join(rows.Err(), rows.Close())
}

// stored is what a table keeps of each row. A table without an addressable
// rowid is named by its key instead.
type stored struct {
	names []string
	rowid string
	// key and at are positions of the key among all and among stored columns.
	key, at []int
}

// all lists every value to copy, the row id last.
func (c stored) all() []string {
	if c.rowid == "" {
		return c.names
	}
	return append(slices.Clone(c.names), c.rowid)
}

func storedColumns(ctx context.Context, from *sql.Conn, name string) (stored, error) {
	var out stored
	var withoutRowID bool
	if err := from.QueryRowContext(ctx, "SELECT wr FROM pragma_table_list WHERE schema='main' AND name=? COLLATE NOCASE", name).Scan(&withoutRowID); err != nil {
		return out, err
	}
	cols, err := from.QueryContext(ctx, "SELECT cid,name,hidden,pk FROM pragma_table_xinfo(?,'main') ORDER BY cid", name)
	if err != nil {
		return out, err
	}
	defer func() { _ = cols.Close() }()
	used := map[string]bool{}
	for cols.Next() {
		var col string
		var cid, hidden, pk int
		if err := cols.Scan(&cid, &col, &hidden, &pk); err != nil {
			return out, err
		}
		used[schema.Fold(col)] = true
		if pk > 0 {
			out.key, out.at = append(out.key, cid), append(out.at, len(out.names))
		}
		if hidden == 0 {
			out.names = append(out.names, quote(col))
		}
	}
	if err := errors.Join(cols.Err(), cols.Close()); err != nil {
		return out, err
	}
	if !withoutRowID {
		out.key, out.at = nil, nil
		out.rowid = rowIDAlias(used)
	}
	return out, nil
}

func rowIDAlias(columns map[string]bool) string {
	for _, id := range []string{"rowid", "_rowid_", "oid"} {
		if !columns[id] {
			return id
		}
	}
	return ""
}

func observableRowIDAlias(ti tableInfo) (alias string, shadowed bool) {
	if ti.WithoutRowID {
		return "", false
	}
	used := make(map[string]bool, len(ti.Columns))
	for _, col := range ti.Columns {
		used[schema.Fold(col.Name)] = true
	}
	alias = rowIDAlias(used)
	return alias, alias == ""
}

func wide(conns []*sql.Conn, work func() error) (err error) {
	for _, c := range conns {
		prior, err := sqlite.Limit(c, lib.SQLITE_LIMIT_COLUMN, hardening.MaxColumns+1)
		if err != nil {
			return err
		}
		defer func() {
			_, reset := sqlite.Limit(c, lib.SQLITE_LIMIT_COLUMN, prior)
			err = errors.Join(err, reset)
		}()
	}
	return work()
}
