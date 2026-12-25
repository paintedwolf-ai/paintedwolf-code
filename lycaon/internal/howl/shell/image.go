package shell

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"modernc.org/sqlite"
)

// A transfer image is a small ordinary SQLite database with one user table and
// its indexes. Never deserialize one from outside before OpenTransfer verified it.
const ImageBytes = 8 << 20

func (s *workspaceStore) withImage(ctx context.Context, b []byte, fn func(context.Context, *sql.Conn) error) (err error) {
	if len(b) > ImageBytes {
		return ErrQuota
	}
	d := sqlite.NewPrivateDriver()
	defer d.ReleasePrivateModules()
	db, c, err := sqlconn.Open(ctx, d, ":memory:?_defensive=1&_dqs=0")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, c.Close(), db.Close()) }()
	if err := sqlconn.Limits(c); err != nil {
		return err
	}
	if b != nil {
		if err := c.Raw(func(raw any) error { return raw.(interface{ Deserialize([]byte) error }).Deserialize(b) }); err != nil {
			return err
		}
	}
	if _, err := c.ExecContext(ctx, "PRAGMA trusted_schema=OFF; PRAGMA temp_store=MEMORY; PRAGMA foreign_keys=ON"); err != nil {
		return err
	}
	var page, limit int
	if err := c.QueryRowContext(ctx, "PRAGMA page_size").Scan(&page); err != nil {
		return err
	}
	if err := c.QueryRowContext(ctx, fmt.Sprintf("PRAGMA max_page_count=%d", ImageBytes/page)).Scan(&limit); err != nil {
		return err
	}
	if limit <= 0 || limit > ImageBytes/page {
		return errors.New("invalid portable page limit")
	}
	return fn(ctx, c)
}

func (s *workspaceStore) snapshotTable(ctx context.Context, name string) (image []byte, canonical string, deps proof, err error) {
	if s.policy.Reserved(name) {
		return nil, "", nil, fail(Unsupported, "protected table")
	}
	deps, err = s.objects(ctx, "main", name)
	if err != nil {
		return nil, "", nil, err
	}
	if err := s.authorize(ctx, deps); err != nil {
		return nil, "", nil, err
	}
	if err := s.c.QueryRowContext(ctx, "SELECT name FROM main.howl_objects WHERE name=? AND kind='table'", name).Scan(&canonical); errors.Is(err, sql.ErrNoRows) {
		return nil, "", nil, classify(UnknownObject, err)
	} else if err != nil {
		return nil, "", nil, err
	}
	err = s.withImage(ctx, nil, func(ctx context.Context, c *sql.Conn) error {
		if _, err := copyTable(ctx, s.c, c, canonical, s.policy); err != nil {
			return err
		}
		return c.Raw(func(raw any) error {
			var err error
			image, err = raw.(interface{ Serialize() ([]byte, error) }).Serialize()
			if err != nil {
				return err
			}
			if len(image) == 0 || len(image) > ImageBytes {
				return ErrQuota
			}
			return nil
		})
	})
	return image, canonical, deps, err
}

// Reprepare every declaration in the destination, limiting its effects to
// creation of this table and its own indexes. Values use bindings throughout.
func copyTable(ctx context.Context, from, to *sql.Conn, name string, policy admit.Policy) (*admit.Plan, error) {
	ddl, err := independentLayout(ctx, from, name)
	if err != nil {
		return nil, err
	}
	table, err := createTable(ctx, to, name, policy, ddl)
	if err != nil {
		return nil, err
	}
	if err := copyValues(ctx, from, to, name, name); err != nil {
		return nil, err
	}
	return table, nil
}

func copyValues(ctx context.Context, from, to *sql.Conn, name, target string) error {
	if err := wide(ctx, []*sql.Conn{from, to}, func() error { return copyRows(ctx, from, to, name, target) }); err != nil {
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
		for _, id := range []string{"rowid", "_rowid_", "oid"} {
			if !used[id] {
				out.rowid = id
				break
			}
		}
	}
	return out, nil
}

// rowIDAlias is the name that reaches a table's rowid, or empty when the
// table's own columns take every one.
func rowIDAlias(columns map[string]bool) string {
	for _, id := range []string{"rowid", "_rowid_", "oid"} {
		if !columns[id] {
			return id
		}
	}
	return ""
}

type declaration struct{ Kind, SQL string }

func declarations(ctx context.Context, from *sql.Conn, name string) ([]declaration, error) {
	rows, err := from.QueryContext(ctx, "SELECT type,sql FROM main.sqlite_schema WHERE tbl_name=? AND sql IS NOT NULL ORDER BY rowid", name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var list []declaration
	for rows.Next() {
		var kind, text string
		if err := rows.Scan(&kind, &text); err != nil {
			return nil, err
		}
		if kind != "table" && kind != "index" && kind != "trigger" {
			return nil, errors.New("unexpected image object")
		}
		list = append(list, declaration{kind, text})
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	return list, nil
}
func createTable(ctx context.Context, to *sql.Conn, name string, policy admit.Policy, ddl []declaration) (*admit.Plan, error) {
	var table *admit.Plan
	for _, entry := range ddl {
		kind, text := entry.Kind, entry.SQL
		if kind != "table" && kind != "index" {
			return nil, errors.New("unexpected object")
		}
		toks, _, err := sqlconn.Lex(to, text)
		if err != nil {
			return nil, err
		}
		if len(toks) < 3 || schema.Fold(toks[0]) != "create" || schema.Fold(toks[1]) != kind && !(kind == "index" && schema.Fold(toks[1]) == "unique" && schema.Fold(toks[2]) == "index") {
			return nil, errors.New("invalid image declaration")
		}
		plan, err := policy.Compile(ctx, to, text, toks)
		if err != nil {
			return nil, err
		}
		if !plan.Writes[admit.Object{DB: "main", Name: schema.Fold(name)}] || plan.Intent != "" || !plan.DDL {
			return nil, errors.New("unexpected image destination")
		}
		if err := sqlconn.Authorize(to, plan.Check); err != nil {
			return nil, err
		}
		_, step := to.ExecContext(ctx, text)
		if err := errors.Join(step, sqlconn.Authorize(to, nil)); err != nil {
			return nil, err
		}
		if kind == "table" {
			table = plan
		}
	}
	if table == nil {
		return nil, fail(UnknownObject, "missing portable table")
	}
	return table, nil
}

func independentLayout(ctx context.Context, from *sql.Conn, name string) ([]declaration, error) {
	var external bool
	if err := from.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_foreign_key_list(?,'main') WHERE "table"<>? COLLATE NOCASE)`, name, name).Scan(&external); err != nil {
		return nil, err
	}
	if external {
		return nil, fail(Unsupported, "cross-table constraints require a grouped transfer")
	}
	list, err := declarations(ctx, from, name)
	if err != nil {
		return nil, err
	}
	if _, triggers := splitTriggers(list); len(triggers) != 0 {
		return nil, errors.New("a table with triggers requires a grouped transfer")
	}
	return list, nil
}

// splitTriggers separates what must exist before a table's rows return from
// what must not see them return.
func splitTriggers(list []declaration) (layout, triggers []declaration) {
	for _, d := range list {
		if d.Kind == "trigger" {
			triggers = append(triggers, d)
		} else {
			layout = append(layout, d)
		}
	}
	return layout, triggers
}
