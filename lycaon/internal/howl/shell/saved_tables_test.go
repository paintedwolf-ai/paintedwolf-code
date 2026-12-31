package shell

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestWidestTableCanBeSaved(t *testing.T) {
	h := graphHost(t)
	columns := make([]string, hardening.MaxColumns)
	for i := range columns {
		columns[i] = fmt.Sprintf("n%d", i)
	}
	invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE w("+strings.Join(columns, ",")+"); INSERT INTO w(rowid,n0,n511) VALUES(12,'first','last')")
	invoke(t, h, "change", 0, "", mainPath, "UPDATE w SET n0='changed'; ")
	invoke(t, h, "changed", 0, "12|changed|last\n", mainPath, "SELECT rowid,n0,n511 FROM w")
	invoke(t, h, "wider", 1, "", mainPath, "CREATE TABLE x("+strings.Join(columns, ",")+",more)")
}

// A saved database is known by the tables that hold its data. Relations and
// views the host declares differently later do not make it unusable, and the
// next writable open brings them up to date.
func TestSavedDatabaseOutlivesHostDeclarations(t *testing.T) {
	// Only a host that declared a relation can have made it.
	const plain = "PRAGMA writable_schema=ON;"
	retired := func(ddl string) string {
		return plain + "INSERT INTO main.sqlite_schema VALUES('table','retired','retired',0,'" + ddl + "')"
	}
	const current = "SELECT group_concat(sql,char(10)) FROM (SELECT sql FROM main.sqlite_schema WHERE sql LIKE 'CREATE V%' ORDER BY name)"
	for name, earlier := range map[string]string{
		"relation added since":   "DROP TABLE main.calls",
		"record added since":     "DROP TABLE main.source_lines",
		"relation removed since": retired("CREATE VIRTUAL TABLE retired USING " + schema.GraphModule),
		"record removed since":   retired("CREATE VIRTUAL TABLE retired USING " + schema.RecordModule),
		"view changed since":     "DROP VIEW main.dependencies; CREATE VIEW main.dependencies AS SELECT 1 AS n",
		"view removed since":     "CREATE VIEW main.retired AS SELECT 1 AS n",
	} {
		t.Run(name, func(t *testing.T) {
			h := graphHost(t)
			invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE kept AS SELECT 1 AS n; CREATE VIEW mine AS SELECT n FROM kept")
			declared := func(change string) (out string) {
				s, err := openWorkspace(t.Context(), Invocation{Broker: h, Budget: h}, mainPath, false)
				testutil.FailErr(t, "open", err)
				if strings.HasPrefix(change, plain) {
					defer func() {
						db, err := sql.Open("sqlite", s.store.leases["main"].Path)
						testutil.FailErr(t, "open the file", err)
						_, err = db.ExecContext(t.Context(), change)
						testutil.FailErr(t, "earlier host", errors.Join(err, db.Close()))
					}()
				}
				defer func() { testutil.FailErr(t, "close", s.close(context.WithoutCancel(t.Context()))) }()
				testutil.FailErr(t, "read", s.store.c.QueryRowContext(t.Context(), current).Scan(&out))
				if change != "" && !strings.HasPrefix(change, plain) {
					_, err := s.store.c.ExecContext(t.Context(), change)
					testutil.FailErr(t, "earlier host", err)
				}
				return out
			}
			want := declared(earlier)
			invoke(t, h, "read", 0, "1\n1\n", "-readonly", mainPath, "SELECT n FROM kept; SELECT n FROM mine")
			invoke(t, h, "write", 0, "1\n2\n", mainPath, "INSERT INTO kept VALUES(2); SELECT n FROM mine")
			if got := declared(""); got != want {
				t.Fatalf("declarations differ:\n%s\n%s", got, want)
			}
		})
	}
}

func TestSavepointRollbackRestoresAppendsAndTempRowsTogether(t *testing.T) {
	h := graphHost(t)
	invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE t(id INTEGER PRIMARY KEY, a TEXT); INSERT INTO t VALUES(1,'one'),(2,'two')")

	invoke(t, h, "savepoint-delete", 0, "", mainPath,
		"BEGIN; CREATE TEMP TABLE hold(id INTEGER); "+
			"SAVEPOINT s; INSERT INTO t VALUES(3,'three'); INSERT INTO hold SELECT id FROM t; ROLLBACK TO s; RELEASE s; "+
			"DELETE FROM t WHERE id=1; COMMIT;")
	invoke(t, h, "committed", 0, "2|two\n", "-readonly", mainPath, "SELECT id, a FROM t ORDER BY id")

	// When a statement fails after rolling back the same savepoint and deleting
	// a row, TempRows is false because tempFilled was also restored.
	_, err := Run(t.Context(), Invocation{
		Args: []string{mainPath,
			"BEGIN; CREATE TEMP TABLE hold(id INTEGER); " +
				"SAVEPOINT s; INSERT INTO t VALUES(4,'four'); INSERT INTO hold SELECT id FROM t; ROLLBACK TO s; RELEASE s; " +
				"DELETE FROM t WHERE id=2; SELECT * FROM missing_after_rollback;"},
		Broker:      h,
		Budget:      h,
		OperationID: "savepoint-fail",
	})
	var stop *StatementError
	if !errors.As(err, &stop) {
		t.Fatalf("expected StatementError, got %v", err)
	}
	if stop.Resume == nil || stop.Resume.Lost.TempRows {
		t.Fatalf("resume = %+v, want TempRows=false after savepoint rollback", stop.Resume)
	}
}
