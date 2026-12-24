package portablepython_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/portablepython/settlementtest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// workload is one piece of work both routes do from the same saved state.
type workload struct {
	name, seed string
	statements []string
	readOnly   bool
	deny       bool
	// differs names each observation that may differ and why the route
	// boundary makes it so.
	differs map[string]string
}

const (
	eachStatementCommits = "sqlite3 saves each statement; a Python program saves once, when it ends"
	reviewsTheResult     = "sqlite3 asks before each statement runs; a Python program asks once, about what it would save"
)

var workloads = []workload{
	{name: "insert", seed: "CREATE TABLE t(k INTEGER PRIMARY KEY, v)", statements: []string{"INSERT INTO t VALUES(1,'a')"}},
	{name: "several statements", seed: "CREATE TABLE t(k INTEGER PRIMARY KEY, v)",
		statements: []string{"INSERT INTO t VALUES(1,'a')", "INSERT INTO t VALUES(2,'b')"},
		differs:    map[string]string{"generation": eachStatementCommits}},
	{name: "transaction", seed: "CREATE TABLE t(k INTEGER PRIMARY KEY, v)",
		statements: []string{"BEGIN", "INSERT INTO t VALUES(1,'a')", "INSERT INTO t VALUES(2,'b')", "COMMIT"}},
	{name: "rollback", seed: "CREATE TABLE t(v);INSERT INTO t VALUES(1)", statements: []string{"BEGIN", "DELETE FROM t", "ROLLBACK"},
		differs: map[string]string{"review": reviewsTheResult}},
	{name: "keyless update", seed: "CREATE TABLE t(v);INSERT INTO t VALUES('same'),('same'),('other')", statements: []string{"UPDATE t SET v='changed' WHERE rowid=2"}},
	{name: "exact bytes", seed: "CREATE TABLE t(k INTEGER PRIMARY KEY, v);INSERT INTO t VALUES(1,x'80'),(2,CAST(x'80' AS TEXT))",
		statements: []string{"UPDATE t SET v=CASE k WHEN 1 THEN x'81' ELSE CAST(x'81' AS TEXT) END"}},
	{name: "storage classes", seed: "CREATE TABLE t(v)", statements: []string{"INSERT INTO t VALUES(NULL),(1),(1.0),('1'),(x'31'),(9223372036854775807),(1e308),('')"}},
	{name: "delete all", seed: "CREATE TABLE t(v);INSERT INTO t VALUES(1),(2)", statements: []string{"DELETE FROM t"}},
	{name: "denied delete", seed: "CREATE TABLE t(v);INSERT INTO t VALUES(1),(2)", statements: []string{"DELETE FROM t"}, deny: true},
	{name: "drop", seed: "CREATE TABLE t(v);INSERT INTO t VALUES(1)", statements: []string{"DROP TABLE t"}},
	{name: "added column", seed: "CREATE TABLE t(v);INSERT INTO t VALUES(1)", statements: []string{"ALTER TABLE t ADD COLUMN w DEFAULT 'd'"}},
	{name: "added then dropped column", seed: "CREATE TABLE t(v);INSERT INTO t VALUES(1)",
		statements: []string{"BEGIN", "ALTER TABLE t ADD COLUMN w", "INSERT INTO t VALUES(2,3)", "ALTER TABLE t DROP COLUMN w", "COMMIT"},
		differs:    map[string]string{"review": reviewsTheResult}},
	{name: "created from a query", seed: "CREATE TABLE t(v);INSERT INTO t VALUES(1),(2)", statements: []string{"CREATE TABLE copy AS SELECT v*2 AS w FROM t"}},
	{name: "index and view", seed: "CREATE TABLE t(v)", statements: []string{"BEGIN", "CREATE UNIQUE INDEX i ON t(v)", "CREATE VIEW doubled AS SELECT v*2 AS w FROM t", "INSERT INTO t VALUES(4)", "COMMIT"}},
	{name: "without rowid", seed: "CREATE TABLE t(a,b,PRIMARY KEY(b,a)) WITHOUT ROWID;INSERT INTO t VALUES(1,2)", statements: []string{"UPDATE t SET a=5"}},
	{name: "cascade", seed: "CREATE TABLE p(id INTEGER PRIMARY KEY);CREATE TABLE c(p REFERENCES p(id) ON DELETE CASCADE);INSERT INTO p VALUES(1),(2);INSERT INTO c VALUES(1),(2)",
		statements: []string{"DELETE FROM p WHERE id=1"}},
	{name: "trigger", seed: "CREATE TABLE t(v);CREATE TABLE audit(v);CREATE TRIGGER note AFTER INSERT ON t BEGIN INSERT INTO audit VALUES(new.v); END",
		statements: []string{"INSERT INTO t VALUES(7)"}},
	{name: "constraint", seed: "CREATE TABLE t(v UNIQUE);INSERT INTO t VALUES(1)", statements: []string{"INSERT INTO t VALUES(1)"},
		differs: map[string]string{"review": reviewsTheResult}},
	{name: "failure after a change", seed: "CREATE TABLE t(v UNIQUE)", statements: []string{"INSERT INTO t VALUES(1)", "INSERT INTO t VALUES(1)", "INSERT INTO t VALUES(2)"}},
	{name: "syntax error", seed: "CREATE TABLE t(v)", statements: []string{"INSERT INTO t VALUES(("}},
	{name: "missing table", seed: "CREATE TABLE t(v)", statements: []string{"INSERT INTO missing VALUES(1)"}},
	{name: "host table", seed: "CREATE TABLE t(v)", statements: []string{"INSERT INTO definitions DEFAULT VALUES"}},
	{name: "host table through a trigger", seed: "CREATE TABLE t(v)",
		statements: []string{"CREATE TRIGGER bad AFTER INSERT ON t BEGIN DELETE FROM howl_objects; END", "INSERT INTO t VALUES(1)"},
		differs:    map[string]string{"review": reviewsTheResult}},
	{name: "read-only", seed: "CREATE TABLE t(v)", statements: []string{"INSERT INTO t VALUES(1)"}, readOnly: true},
	{name: "temporary only", seed: "CREATE TABLE t(v)", statements: []string{"CREATE TEMP TABLE scratch AS SELECT 1 AS v", "INSERT INTO scratch VALUES(2)"}},
	{name: "open transaction at exit", seed: "CREATE TABLE t(v)", statements: []string{"BEGIN", "INSERT INTO t VALUES(1)"},
		differs: map[string]string{"review": reviewsTheResult}},
}

// observations is what a route left behind, by name.
type observations map[string]string

func undeclared(sqlite3, python observations, differs map[string]string) []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(sqlite3)) {
		_, declared := differs[name]
		if same := sqlite3[name] == python[name]; same == declared {
			out = append(out, fmt.Sprintf("%s (declared %t)\n  sqlite3: %s\n  python:  %s", name, declared, sqlite3[name], python[name]))
		}
	}
	return out
}

func observeSaved(t *testing.T, path string) observations {
	t.Helper()
	reserved, err := schema.Objects()
	testutil.FailErr(t, "schema", err)
	host := map[string]bool{}
	for _, o := range reserved {
		host[schema.Fold(o.Name)] = true
	}
	db, err := sql.Open("sqlite", path+"?mode=ro")
	testutil.FailErr(t, "open saved image", err)
	defer func() { _ = db.Close() }()
	list := func(query string) []string {
		rows, err := db.QueryContext(t.Context(), query)
		testutil.FailErr(t, query, err)
		defer func() { _ = rows.Close() }()
		names, err := rows.Columns()
		testutil.FailErr(t, "columns", err)
		var out []string
		for rows.Next() {
			values := make([]sql.NullString, len(names))
			args := make([]any, len(names))
			for i := range values {
				args[i] = &values[i]
			}
			testutil.FailErr(t, "scan", rows.Scan(args...))
			var cells []string
			for _, v := range values {
				cells = append(cells, v.String)
			}
			out = append(out, strings.Join(cells, "|"))
		}
		testutil.FailErr(t, "rows", rows.Err())
		return out
	}
	quote := func(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }
	out := observations{
		"generation": strings.Join(list("SELECT generation FROM howl_owner WHERE id=1"), ""),
		"evidence":   strings.Join(list("SELECT name,evidence FROM howl_objects ORDER BY name"), "\n"),
	}
	var definitions, rows []string
	for _, line := range list("SELECT type,name,ifnull(sql,'') FROM sqlite_schema ORDER BY type,name") {
		parts := strings.SplitN(line, "|", 3)
		if host[schema.Fold(parts[1])] || strings.HasPrefix(schema.Fold(parts[1]), "howl_") || strings.HasPrefix(parts[1], "sqlite_") {
			continue
		}
		definitions = append(definitions, line)
		if parts[0] != "table" {
			continue
		}
		var cells []string
		for _, column := range list("SELECT name FROM pragma_table_info('" + strings.ReplaceAll(parts[1], "'", "''") + "')") {
			cells = append(cells, "quote("+quote(column)+")||typeof("+quote(column)+")||hex("+quote(column)+")")
		}
		for _, row := range list("SELECT " + strings.Join(cells, ",") + " FROM " + quote(parts[1]) + " ORDER BY 1") {
			rows = append(rows, parts[1]+": "+row)
		}
	}
	out["schema"], out["rows"] = strings.Join(definitions, "\n"), strings.Join(rows, "\n")
	return out
}

// runWorkload does the same work through one route and reports what is left.
func runWorkload(t *testing.T, route string, w workload) observations {
	t.Helper()
	s := newStagedDatabase(t, !w.readOnly, w.seed)
	destructive := false
	reviewed := map[string]bool{}
	admit := func(write shell.Write) error {
		destructive = destructive || write.Destructive
		for name := range write.Effects {
			reviewed[name] = true
		}
		if w.deny {
			return &shell.IntentOutcomeError{State: "refused", Err: errors.New("not approved")}
		}
		return nil
	}
	refusal := ""
	if route == "sqlite3" {
		args := []string{s.databases.Roots[s.databases.Order[0]], strings.Join(w.statements, ";\n")}
		if w.readOnly {
			args = append([]string{"-readonly"}, args...)
		}
		_, err := shell.Run(t.Context(), shell.Invocation{
			Args: args, Broker: s.databases.Broker, Budget: s.databases.Budget, OperationID: "work",
			AdmitWrite: func(_ context.Context, write shell.Write) error { return admit(write) },
		})
		if err != nil {
			refusal = string(shell.Kind(err))
		}
	} else {
		receipts := settlementtest.Open(t, t.TempDir())
		s.databases.SettlementStore = receipts
		s.databases.AdmitWrite = func(_ context.Context, _ string, write shell.Write) error { return admit(write) }
		statements, err := json.Marshal(w.statements)
		testutil.FailErr(t, "statements", err)
		resp := s.run(t, `
db = sqlite3.connect(PATH, isolation_level=None)
try:
    for statement in `+string(statements)+`:
        db.execute(statement).fetchall()
except sqlite3.Error as e:
    print(e.host_code, end="")
`)
		if resp.ExitCode != 0 {
			t.Fatalf("program: %+v", resp)
		}
		refusal = resp.Stdout
		if d := resp.Databases; d != nil && d.Outcome != portablepython.DatabasePublished {
			refusal += d.Reason
		}
	}
	out := observeSaved(t, s.committed)
	out["refusal"] = refusal
	out["review"] = fmt.Sprintf("destructive=%t %v", destructive, slices.Sorted(maps.Keys(reviewed)))
	return out
}

// TestRoutesLeaveTheSameState runs every workload through sqlite3 and through
// Python and compares the saved result. A difference must be declared, and a
// declared difference must be there.
func TestRoutesLeaveTheSameState(t *testing.T) {
	for _, w := range workloads {
		t.Run(w.name, func(t *testing.T) {
			for _, difference := range undeclared(runWorkload(t, "sqlite3", w), runWorkload(t, "python", w), w.differs) {
				t.Error(difference)
			}
		})
	}
	// The comparison notices one more row on one route.
	extra := workloads[0]
	extra.statements = append(slices.Clone(extra.statements), "INSERT INTO t VALUES(9,'extra')")
	if len(undeclared(runWorkload(t, "sqlite3", workloads[0]), runWorkload(t, "python", extra), nil)) == 0 {
		t.Fatal("an extra row on one route went unnoticed")
	}
}
