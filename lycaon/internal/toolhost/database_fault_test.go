package toolhost

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

// A route that cannot read what it needs says so. It never takes the failed
// read for a wrong name, a lost permission or a chat without databases, and a
// route that needs nothing of what failed answers as before. Python and the
// command give the same question the same answer.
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
	// A failure is a code and the fact that names its cause.
	type failure struct{ code, fact string }
	unreadable := failure{policycode.CommandDatabaseStateUnverified.String(), "database_unreadable"}
	busy := failure{policycode.CommandDatabaseStopped.String(), "database_busy"}
	type answer struct {
		text   string
		failed failure
	}
	routes := map[string]func() answer{}
	for route, read := range map[string][2]string{"python": {"django", "SELECT count(*) FROM kept"}, "python records": {"records", "SELECT 7"}} {
		routes[route] = func() answer {
			out, err := n.invokePython(t, map[string]any{"code": "import sqlite3\ntry:\n    with sqlite3.connect(\"$db/" + read[0] + ".db\") as c:\n        print(c.execute(\"" + read[1] + "\").fetchone()[0])\nexcept sqlite3.DatabaseError as e:\n    print(e)\n"})
			testutil.FailErr(t, "python", err)
			for _, failed := range []failure{unreadable, busy} {
				if out.Stdout == failed.code+": "+failed.fact+"\n" {
					return answer{out.Stdout, failed}
				}
			}
			return answer{text: out.Stdout}
		}
	}
	for route, script := range map[string]string{
		"query":      `sqlite3 "$db/django.db" "SELECT count(*) FROM kept"`,
		"records":    `sqlite3 "$db/records.db" "SELECT 7"`,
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
			for _, failed := range []failure{unreadable, busy} {
				if out.Refusal.Code == failed.code && out.Refusal.Details[failed.fact] == true && out.CompletedEffects == 0 {
					return answer{out.Refusal.Code, failed}
				}
			}
			return answer{text: out.Refusal.Code}
		}
	}
	healthy := map[string]answer{}
	for route, ask := range routes {
		if healthy[route] = ask(); healthy[route].failed != (failure{}) || healthy[route].text == "" {
			t.Fatalf("healthy %s = %+v", route, healthy[route])
		}
	}
	rows, err := ledger.QueryContext(t.Context(), "SELECT name FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%'")
	testutil.FailErr(t, "list ledger", err)
	defer func() { _ = rows.Close() }()
	type fault struct {
		name    string
		failure failure
		// folder says that the fault concerns only one folder.
		folder     bool
		start, end func()
	}
	queries := db.New(n.f.Database)
	faults := []fault{{"the chat's records", unreadable, false, func() {
		n.recordsFault = errors.New("worker lineage unread")
	}, func() { n.recordsFault = nil }}, {"a folder that is not being moved", busy, true, func() {
		testutil.FailErr(t, "start move", queries.CreateProjectPromotion(t.Context(), db.CreateProjectPromotionParams{
			ProjectID: testdbseed.DefaultProjectID, RootID: "django", SourcePath: n.f.Dir, DestinationPath: "/moved", StagePath: "/stage",
			ReservationPath: "/reservation", CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z",
		}))
	}, func() {
		_, err := n.f.Database.ExecContext(t.Context(), "DELETE FROM project_promotions")
		testutil.FailErr(t, "end move", err)
	}}, {"the database folder", unreadable, false, func() {
		testutil.FailErr(t, "move folder", os.Rename(private, private+"_moved"))
		testutil.FailErr(t, "replace folder", os.Mkdir(private, 0o700))
	}, func() {
		testutil.FailErr(t, "remove replacement", os.RemoveAll(private))
		testutil.FailErr(t, "return folder", os.Rename(private+"_moved", private))
	}}}
	for rows.Next() {
		var name string
		testutil.FailErr(t, "scan ledger", rows.Scan(&name))
		faults = append(faults, fault{name, unreadable, false, func() { rename(name, name+"_moved") }, func() { rename(name+"_moved", name) }})
	}
	testutil.FailErr(t, "read ledger", errors.Join(rows.Err(), rows.Close()))
	reached := map[string]bool{}
	for _, fault := range faults {
		fault.start()
		answers := map[string]answer{}
		for route, ask := range routes {
			got := ask()
			answers[route] = got
			failed := got.failed == fault.failure
			reached[route] = reached[route] || failed
			if !failed && got != healthy[route] {
				t.Errorf("%s without %s: %+v, want %+v or %+v", route, fault.name, got, healthy[route], fault.failure)
			}
		}
		for python, asked := range map[string]string{"python": "read-only", "python records": "records"} {
			if answers[python].failed != answers[asked].failed {
				t.Errorf("without %s %s says %+v and the command %+v", fault.name, python, answers[python], answers[asked])
			}
		}
		if fault.folder && (answers["read-only"].failed != fault.failure || answers["records"] != healthy["records"]) {
			t.Errorf("without %s its database says %+v and the records %+v", fault.name, answers["read-only"], answers["records"])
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
