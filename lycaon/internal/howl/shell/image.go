package shell

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"modernc.org/sqlite"
)

// A transfer image is a small ordinary SQLite database containing a single
// selected user table, its indexes and a provenance manifest. Never deserialize
// bytes from an external source before verifying the detached signature.
const ImageBytes = 8 << 20

type imageManifest struct {
	RootID, Table, Schema string
	Generation            int64
	Sources               []Source
}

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
	return sqlconn.Meter(ctx, c, sqlconn.StorageDeadline, func(ctx context.Context) error { return fn(ctx, c) })
}

func (s *workspaceStore) snapshotTable(ctx context.Context, name string) ([]byte, proof, error) {
	if s.policy.Reserved(name) {
		return nil, nil, fail(Unsupported, "protected table")
	}
	deps, err := s.objects(ctx, "main", name)
	if err != nil {
		return nil, nil, err
	}
	if err := s.authorize(ctx, deps); err != nil {
		return nil, nil, err
	}
	var canonical string
	if err := s.c.QueryRowContext(ctx, "SELECT name FROM main.howl_objects WHERE name=? AND kind='table'", name).Scan(&canonical); errors.Is(err, sql.ErrNoRows) {
		return nil, nil, classify(UnknownObject, err)
	} else if err != nil {
		return nil, nil, err
	}
	m := imageManifest{s.leases["main"].RootID, canonical, schema.Digest(), s.generations["main"], deps.ordered()}
	manifest, err := json.Marshal(m)
	if err != nil {
		return nil, nil, err
	}
	var image []byte
	err = s.withImage(ctx, nil, func(ctx context.Context, c *sql.Conn) error {
		if _, err := c.ExecContext(ctx, "CREATE TABLE howl_manifest(value TEXT NOT NULL)"); err != nil {
			return err
		}
		if _, err := c.ExecContext(ctx, "INSERT INTO howl_manifest VALUES(?)", string(manifest)); err != nil {
			return err
		}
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
	return image, deps, err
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
	names, err := storedColumns(ctx, from, name)
	if err != nil {
		return err
	}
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
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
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

func storedColumns(ctx context.Context, from *sql.Conn, name string) ([]string, error) {
	var withoutRowID bool
	if err := from.QueryRowContext(ctx, "SELECT wr FROM pragma_table_list WHERE schema='main' AND name=?", name).Scan(&withoutRowID); err != nil {
		return nil, err
	}
	cols, err := from.QueryContext(ctx, "SELECT name,hidden FROM pragma_table_xinfo(?,'main') ORDER BY cid", name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = cols.Close() }()
	var names []string
	used := map[string]bool{}
	for cols.Next() {
		var col string
		var hidden int
		if err := cols.Scan(&col, &hidden); err != nil {
			return nil, err
		}
		used[schema.Fold(col)] = true
		if hidden == 0 {
			names = append(names, quote(col))
		}
	}
	if err := errors.Join(cols.Err(), cols.Close()); err != nil {
		return nil, err
	}
	if !withoutRowID {
		if alias := rowIDAlias(used); alias != "" {
			names = append(names, alias)
		}
	}
	return names, nil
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
