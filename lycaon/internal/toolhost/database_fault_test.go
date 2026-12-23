package toolhost

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

// A database the host could not open is reported as unreadable however the
// command or Python addresses it. No route takes the failed read for a wrong
// name, a lost permission or a chat without databases.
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
	rename := func(db *sql.DB, from, to string) {
		t.Helper()
		_, err := db.ExecContext(context.Background(), "ALTER TABLE "+from+" RENAME TO "+to)
		testutil.FailErr(t, "rename "+from, err)
	}
	scripts := map[string]string{
		"query":      `sqlite3 "$db/django.db" "SELECT count(*) FROM kept"`,
		"read-only":  `sqlite3 -readonly "$db/django.db" "SELECT count(*) FROM kept"`,
		"attach":     `sqlite3 "$db/django.db" "ATTACH '$db/peer.db' AS p; SELECT count(*) FROM kept"`,
		"file":       `cat "$db/django.db"`,
		"other name": `sqlite3 "$db/unlisted.db" .tables`,
	}
	const guest = "import sqlite3\ntry:\n    with sqlite3.connect(\"$db/django.db\") as c:\n        print(c.execute(\"SELECT count(*) FROM kept\").fetchone()[0])\nexcept sqlite3.DatabaseError as e:\n    print(e)\n"
	unreadable := policycode.CommandDatabaseStateUnverified.String()
	for table, db := range map[string]*sql.DB{"namespaces": ledger, "reservations": ledger, "incarnations": ledger} {
		rename(db, table, table+"_moved")
		for route, script := range scripts {
			raw, err := n.f.Call(t, n.ctx, script)
			testutil.FailErr(t, route, err)
			var out command.ProgramOutcome
			testutil.FailErr(t, "decode", json.Unmarshal([]byte(raw), &out))
			if out.Refusal == nil || out.Refusal.Code != unreadable || out.Refusal.Details["database_unreadable"] != true || out.CompletedEffects != 0 {
				t.Errorf("%s without %s: %+v %+v", route, table, out, out.Refusal)
			}
		}
		out, err := n.invokePython(t, map[string]any{"code": guest})
		testutil.FailErr(t, "python", err)
		if out.Stdout != unreadable+": database_unreadable\n" {
			t.Errorf("python without %s: %+v", table, out)
		}
		rename(db, table+"_moved", table)
		if healed := callComposedProgram(t, n.f, scripts["query"]); healed.Status != 0 || healed.Stdout != "0\n" {
			t.Errorf("after %s came back: %+v %+v", table, healed, healed.Refusal)
		}
	}
}
