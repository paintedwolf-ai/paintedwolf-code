package toolhost

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

// A route that cannot read what it needs says so. It never takes the failed
// read for a wrong name, a lost permission or a chat without databases, and a
// route that needs nothing of what failed answers as before.
func TestDatabaseRoutesReportAFailedOpen(t *testing.T) {
	n := newNamespaceFixture(t)
	if made := callComposedProgram(t, n.f, `sqlite3 "$db/django.db" "CREATE TABLE kept(i)"`); made.Status != 0 {
		t.Fatalf("seed %+v", made)
	}
	private, err := n.folders.DatabasePath("abcdefghij")
	testutil.FailErr(t, "private directory", err)
	ledger, err := sql.Open("sqlite", filepath.Join(private, "bindings.sqlite"))
	testutil.FailErr(t, "open ledger", err)
	t.Cleanup(func() { testutil.FailErr(t, "close ledger", ledger.Close()) })
	rename := func(from, to string) {
		t.Helper()
		_, err := ledger.ExecContext(context.Background(), `ALTER TABLE "`+from+`" RENAME TO "`+to+`"`)
		testutil.FailErr(t, "rename "+from, err)
	}
	unreadable := policycode.CommandDatabaseStateUnverified.String()
	type answer struct {
		text   string
		failed bool
	}
	routes := map[string]func() answer{"python": func() answer {
		out, err := n.invokePython(t, map[string]any{"code": "import sqlite3\ntry:\n    with sqlite3.connect(\"$db/django.db\") as c:\n        print(c.execute(\"SELECT count(*) FROM kept\").fetchone()[0])\nexcept sqlite3.DatabaseError as e:\n    print(e)\n"})
		testutil.FailErr(t, "python", err)
		return answer{out.Stdout, out.Stdout == unreadable+": "+string(shell.Unreadable)+"\n"}
	}}
	for route, script := range map[string]string{
		"query":      `sqlite3 "$db/django.db" "SELECT count(*) FROM kept"`,
		"read-only":  `sqlite3 -readonly "$db/django.db" "SELECT count(*) FROM kept"`,
		"attach":     `sqlite3 "$db/django.db" "ATTACH '$db/peer.db' AS p; SELECT count(*) FROM kept"`,
		"list":       `ls "$db"`,
		"file":       `cat "$db/django.db"`,
		"other name": `sqlite3 "$db/unlisted.db" .tables`,
	} {
		routes[route] = func() answer {
			raw, err := n.f.Call(t, n.ctx, script)
			testutil.FailErr(t, route, err)
			var out command.ProgramOutcome
			testutil.FailErr(t, "decode", json.Unmarshal([]byte(raw), &out))
			if out.Refusal == nil {
				return answer{text: out.Stdout}
			}
			return answer{out.Refusal.Code, out.Refusal.Code == unreadable && out.Refusal.Details["database_reason"] == string(shell.Unreadable) && out.CompletedEffects == 0}
		}
	}
	healthy := map[string]answer{}
	for route, ask := range routes {
		if healthy[route] = ask(); healthy[route].failed || healthy[route].text == "" {
			t.Fatalf("healthy %s = %+v", route, healthy[route])
		}
	}
	rows, err := ledger.QueryContext(t.Context(), "SELECT name FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%'")
	testutil.FailErr(t, "list ledger", err)
	defer func() { _ = rows.Close() }()
	type fault struct {
		name       string
		start, end func()
	}
	faults := []fault{{"the database folder", func() {
		testutil.FailErr(t, "move folder", os.Rename(private, private+"_moved"))
		testutil.FailErr(t, "replace folder", os.Mkdir(private, 0o700))
	}, func() {
		testutil.FailErr(t, "remove replacement", os.RemoveAll(private))
		testutil.FailErr(t, "return folder", os.Rename(private+"_moved", private))
	}}}
	for rows.Next() {
		var name string
		testutil.FailErr(t, "scan ledger", rows.Scan(&name))
		faults = append(faults, fault{name, func() { rename(name, name+"_moved") }, func() { rename(name+"_moved", name) }})
	}
	testutil.FailErr(t, "read ledger", errors.Join(rows.Err(), rows.Close()))
	reached := map[string]bool{}
	for _, fault := range faults {
		fault.start()
		for route, ask := range routes {
			got := ask()
			reached[route] = reached[route] || got.failed
			if !got.failed && got != healthy[route] {
				t.Errorf("%s without %s: %+v, want %+v or a failed read", route, fault.name, got, healthy[route])
			}
		}
		fault.end()
		for route, ask := range routes {
			if got := ask(); got != healthy[route] {
				t.Errorf("%s after %s came back: %+v, want %+v", route, fault.name, got, healthy[route])
			}
		}
	}
	for route := range routes {
		if !reached[route] {
			t.Errorf("no failed read reached %s", route)
		}
	}
}
