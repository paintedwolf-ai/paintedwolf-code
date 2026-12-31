package admit

import (
	"maps"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/hardening"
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
		"CREATE TRIGGER t BEFORE DELETE ON calls BEGIN SELECT 1;END", "CREATE VIRTUAL TABLE t USING fts5",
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

func TestWriteActionsReturnsFreshCopy(t *testing.T) {
	first := WriteActions()
	if len(first) == 0 {
		t.Fatal("WriteActions returned empty slice")
	}
	want := first[0]
	first[0] = 0
	second := WriteActions()
	if second[0] != want {
		t.Fatalf("WriteActions mutated: got %d, want %d", second[0], want)
	}
}

// TestOnlyApprovedModulesAreReadable ranges over every module this SQLite
// build has. A table the agent made under the same name stays readable.
func TestOnlyApprovedModulesAreReadable(t *testing.T) {
	ctx := t.Context()
	db, c, err := sqlconn.Open(ctx, sqlite.NewPrivateDriver(), ":memory:?_dqs=0&_defensive=1")
	testutil.FailErr(t, "open", err)
	defer db.Close()
	defer c.Close()
	var modules []string
	rows, err := c.QueryContext(ctx, "SELECT DISTINCT lower(name) FROM pragma_module_list")
	testutil.FailErr(t, "modules", err)
	defer rows.Close()
	for rows.Next() {
		var name string
		testutil.FailErr(t, "scan", rows.Scan(&name))
		modules = append(modules, name)
	}
	testutil.FailErr(t, "modules", rows.Err())
	a := Policy{Objects: map[string]schema.Object{}, Schemas: map[string]bool{"main": true, "temp": true}}
	compile := func(query string) error {
		toks, _, err := sqlconn.Lex(c, query)
		testutil.FailErr(t, "lex", err)
		_, err = a.Compile(t.Context(), c, query, toks)
		return err
	}
	refused := 0
	for _, name := range modules {
		if hardening.ModuleAllowed(name) || a.Reserved(name) {
			continue
		}
		view := "CREATE TEMP VIEW through AS SELECT * FROM " + name
		_, err := c.ExecContext(ctx, view)
		testutil.FailErr(t, view, err)
		for _, query := range []string{
			"SELECT * FROM " + name, "SELECT count(*) FROM " + name, "SELECT other.* FROM main." + strings.ToUpper(name) + " AS other",
			"SELECT * FROM through", "SELECT EXISTS(SELECT 1 FROM " + name + ")",
			"WITH " + name + " AS (SELECT 1 AS n) SELECT count(*) FROM through",
		} {
			if compile(query) == nil {
				t.Errorf("admitted %q", query)
			}
		}
		refused++
		_, err = c.ExecContext(ctx, "DROP VIEW through; CREATE TABLE main."+name+"(own)")
		testutil.FailErr(t, "create own "+name, err)
		for _, query := range []string{"SELECT own FROM " + name, "SELECT count(*) FROM main." + name} {
			if err := compile(query); err != nil {
				t.Errorf("refused the agent's own table %q: %v", query, err)
			}
		}
		_, err = c.ExecContext(ctx, "DROP TABLE main."+name+"; CREATE TEMP TABLE "+name+"(own)")
		testutil.FailErr(t, "create own TEMP "+name, err)
		if query := "SELECT count(*) FROM temp." + name + ", main." + name; compile(query) == nil {
			t.Errorf("admitted %q", query)
		}
		_, err = c.ExecContext(ctx, "DROP TABLE temp."+name)
		testutil.FailErr(t, "drop own TEMP "+name, err)
	}
	if refused == 0 {
		t.Fatal("this SQLite build reports no unapproved module")
	}
}
