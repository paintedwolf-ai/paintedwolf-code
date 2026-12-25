package admit

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/testutil"
	"modernc.org/sqlite"
)

func TestPreparedActions(t *testing.T) {
	ctx := t.Context()
	db, c, err := sqlconn.Open(ctx, sqlite.NewPrivateDriver(), ":memory:?_dqs=0&_defensive=1")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	defer c.Close()
	if _, err := c.ExecContext(ctx, schema.Reference()+"; CREATE TABLE queue(id INTEGER PRIMARY KEY,n TEXT); CREATE VIEW v AS SELECT caller FROM calls;"); err != nil {
		t.Fatalf("schema: %v", err)
	}
	a := Policy{Objects: make(map[string]schema.Object), Schemas: map[string]bool{"main": true, "temp": true, schema.CatalogSchema: true}}
	objects, err := schema.Objects()
	if err != nil {
		t.Fatalf("objects: %v", err)
	}
	for _, o := range objects {
		a.Objects[o.Qualified()] = o
	}
	for _, q := range []string{
		"ATTACH '/tmp/foo' AS another", "DELETE FROM calls", "DROP TABLE calls", "INSERT INTO calls SELECT * FROM calls",
		"CREATE INDEX q ON calls(path)", "CREATE TEMP TABLE CALLS(i)", "CREATE VIEW howl_secret AS SELECT 1",
		"CREATE TRIGGER t BEFORE DELETE ON queue BEGIN SELECT 1;END", "CREATE VIRTUAL TABLE t USING fts5",
		"DELETE FROM catalog.investigations", "PRAGMA writable_schema=ON", "PRAGMA foreign_keys=OFF",
		"EXPLAIN SELECT load_extension('u')", "EXPLAIN QUERY PLAN DELETE FROM calls",
		"SELECT load_extension('u')", "SELECT * FROM sqlite_schema", "CREATE TABLE x AS SELECT * FROM sqlite_master",
		"ALTER TABLE calls ADD COLUMN hacked", "SELECT 1; DELETE FROM calls",
	} {
		toks, _, err := sqlconn.Lex(c, q)
		if err != nil {
			t.Fatalf("lex: %v", err)
		}
		if _, err := a.Compile(t.Context(), c, q, toks); err == nil {
			t.Errorf("admitted %q", q)
		} else {
			t.Logf("denied %q: %v", q, err)
		}
	}
	for _, q := range []string{
		"SELECT caller,row_number() OVER (ORDER BY line) FROM calls",
		"SELECT caller FROM calls UNION SELECT name FROM definitions",
		"EXPLAIN SELECT caller FROM calls",
		"EXPLAIN QUERY PLAN SELECT caller FROM calls JOIN definitions ON definitions.id=calls.callee_id",
		"WITH RECURSIVE walk(n) AS (SELECT line FROM calls UNION ALL SELECT n+1 FROM walk WHERE n<4) SELECT max(n) FROM walk",
		"SELECT count(*) FROM calls", "SELECT * FROM v", "WITH x AS (SELECT * FROM calls) SELECT caller FROM x",
		"SELECT EXISTS(SELECT 1 FROM calls WHERE path='absent')",
		"CREATE TABLE candidates AS SELECT * FROM calls", "INSERT INTO queue SELECT NULL,callee FROM calls",
		"CREATE TEMP TABLE q AS SELECT caller FROM calls",
	} {
		toks, _, err := sqlconn.Lex(c, q)
		if err != nil {
			t.Fatalf("lex: %v", err)
		}
		p, err := a.Compile(t.Context(), c, q, toks)
		if err != nil {
			t.Errorf("denied %q: %v", q, err)
			continue
		}
		if p.Reads[Object{"main", "calls"}] == nil {
			t.Errorf("missing calls dependency in %s: %+v", q, p.Reads)
		}
		executed := map[Action]bool{}
		if err := sqlconn.Authorize(c, func(code sqlite.AuthorizerActionCode, x, y, db, origin string) sqlite.AuthorizerReturnCode {
			executed[Action{code, x, y, db, origin}] = true
			return p.Check(code, x, y, db, origin)
		}); err != nil {
			t.Fatalf("install frozen plan: %v", err)
		}
		if _, err := c.ExecContext(ctx, "SELECT * FROM nodes"); err == nil {
			t.Fatalf("allowed changed dependencies for %q", q)
		}
		clear(executed)
		if _, err := c.ExecContext(ctx, q); err != nil {
			t.Errorf("reprepare %q: %v", q, err)
		}
		t.Logf("sql=%s prepared=%+v executed=%+v", q, p.actions, executed)
		if !maps.Equal(p.actions, executed) {
			t.Errorf("prepared and executed authority differ for %q", q)
		}
		if err := sqlconn.Authorize(c, nil); err != nil {
			t.Fatalf("reset policy: %v", err)
		}
	}
}

// SQLite applies some settings while it prepares the PRAGMA that names them, so
// a refusal that comes later leaves the setting changed.
func TestNoPragmaChangesTheConnection(t *testing.T) {
	ctx := t.Context()
	db, c, err := sqlconn.Open(ctx, sqlite.NewPrivateDriver(), ":memory:")
	testutil.FailErr(t, "open", err)
	defer db.Close()
	defer c.Close()
	names := column(t, c, "SELECT name FROM pragma_pragma_list ORDER BY name")
	state := func() map[string]string {
		values := map[string]string{"LIKE": strings.Join(column(t, c, "SELECT 'a' LIKE 'A'"), "")}
		for _, name := range names {
			values[name] = rowsOf(ctx, c, "PRAGMA "+name)
		}
		return values
	}
	a := Policy{Schemas: map[string]bool{"main": true, "temp": true}}
	// The first reading opens the temporary schema, and the first schema lookup
	// registers the table it reads.
	state()
	_, err = a.scope(ctx, c)
	testutil.FailErr(t, "look up the schemas", err)
	before := state()
	refused := 0
	for _, name := range names {
		for _, prefix := range []string{"", "main."} {
			for _, value := range []string{"0", "1", "2", "1024", "'UTF-16'", "WAL"} {
				query := "PRAGMA " + prefix + name + "=" + value
				toks, _, err := sqlconn.Lex(c, query)
				testutil.FailErr(t, "lex "+query, err)
				if _, err := a.Compile(ctx, c, query, toks); err != nil {
					refused++
				} else {
					_ = rowsOf(ctx, c, query)
				}
				after := state()
				for setting, was := range before {
					if after[setting] != was {
						t.Errorf("%q changed %s from %q to %q", query, setting, was, after[setting])
					}
				}
				before = after
			}
		}
	}
	if len(names) == 0 || refused == 0 {
		t.Fatalf("refused %d statements over %d names", refused, len(names))
	}
}

func column(t *testing.T, c *sql.Conn, query string) (values []string) {
	t.Helper()
	rows, err := c.QueryContext(t.Context(), query)
	testutil.FailErr(t, query, err)
	defer rows.Close()
	for rows.Next() {
		var value string
		testutil.FailErr(t, query, rows.Scan(&value))
		values = append(values, value)
	}
	testutil.FailErr(t, query, rows.Err())
	return values
}

// rowsOf returns everything a statement answers, its error included.
func rowsOf(ctx context.Context, c *sql.Conn, query string) string {
	rows, err := c.QueryContext(ctx, query)
	if err != nil {
		return err.Error()
	}
	defer rows.Close()
	cols, err := rows.Columns()
	var out strings.Builder
	for err == nil && rows.Next() {
		values, targets := make([]any, len(cols)), make([]any, len(cols))
		for i := range values {
			targets[i] = &values[i]
		}
		err = rows.Scan(targets...)
		fmt.Fprintln(&out, values...)
	}
	return fmt.Sprint(out.String(), errors.Join(err, rows.Err()))
}

// Keep the driver statement alive while SQLite's schema cookie changes.
// The next step must automatically reprepare under the frozen authority.
func TestAutomaticReprepare(t *testing.T) {
	ctx := t.Context()
	db, c, err := sqlconn.Open(ctx, sqlite.NewPrivateDriver(), ":memory:")
	testutil.FailErr(t, "open", err)
	defer db.Close()
	defer c.Close()
	if _, err = c.ExecContext(ctx, "CREATE TABLE permitted(x); INSERT INTO permitted VALUES(1); CREATE TABLE hidden(x); INSERT INTO hidden VALUES(2); CREATE VIEW v AS SELECT x FROM permitted"); err != nil {
		testutil.FailErr(t, "exec context", err)
	}
	a := Policy{Schemas: map[string]bool{"main": true}}
	const query = "SELECT x FROM v"
	toks, _, err := sqlconn.Lex(c, query)
	testutil.FailErr(t, "lex", err)
	p, err := a.Compile(t.Context(), c, query, toks)
	testutil.FailErr(t, "compile", err)
	var drift, denied bool
	if err := sqlconn.Authorize(c, func(code sqlite.AuthorizerActionCode, x, y, db, origin string) sqlite.AuthorizerReturnCode {
		if drift {
			return sqlite.AuthorizerOK
		}
		decision := p.Check(code, x, y, db, origin)
		if code == sqlite.AuthRead && x == "hidden" && decision == sqlite.AuthorizerDeny {
			denied = true
		}
		return decision
	}); err != nil {
		testutil.FailErr(t, "statement", err)
	}
	stmt, err := c.PrepareContext(ctx, query)
	testutil.FailErr(t, "prepare context", err)
	defer stmt.Close()
	var got int
	if err := stmt.QueryRowContext(ctx).Scan(&got); err != nil || got != 1 {
		t.Fatalf("control %d %v", got, err)
	}
	drift = true
	if _, err := c.ExecContext(ctx, "DROP VIEW v; CREATE VIEW v AS SELECT x FROM hidden"); err != nil {
		testutil.FailErr(t, "exec context", err)
	}
	drift = false
	if err := stmt.QueryRowContext(ctx).Scan(&got); err == nil || !denied {
		t.Fatalf("reprepare changed authority got=%d denied=%v err=%v", got, denied, err)
	}
}
