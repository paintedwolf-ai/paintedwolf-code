package shell

import (
	"bytes"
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

func undo(t *testing.T, h *testHost, id string, generation int64) {
	t.Helper()
	if r, err := Restore(t.Context(), transferOwner(h, id, mainPath), generation); err != nil || len(r.Commits) != 1 {
		t.Fatalf("restore %+v %v", r, err)
	}
}

// An undo answers with what was committed before the transaction, whatever
// that transaction did to the table before its first destructive statement.
func TestUndoReturnsCommittedState(t *testing.T) {
	shapes := map[string]string{
		"rowid":         "CREATE TABLE t(id INTEGER PRIMARY KEY, a TEXT, b)",
		"autoincrement": "CREATE TABLE t(id INTEGER PRIMARY KEY AUTOINCREMENT, a TEXT, b)",
		"plain":         "CREATE TABLE t(id, a TEXT, b)",
		"keyed":         "CREATE TABLE t(a TEXT COLLATE NOCASE, id, b, PRIMARY KEY(id,a)) WITHOUT ROWID",
	}
	const dump = "SELECT sql FROM sqlite_schema WHERE tbl_name='t' ORDER BY name; SELECT id,typeof(id),a,quote(b) FROM t ORDER BY id;"
	for _, before := range []string{
		"",
		"INSERT INTO t(id,a,b) VALUES(4,'x',1),(9,'x',2),(-3,'x',3);",
		"INSERT INTO t(id,a,b) SELECT id+100,a||'n',b FROM t;",
		"CREATE INDEX added ON t(b); INSERT INTO t(id,a,b) VALUES(50,'x',1);",
		"ALTER TABLE t ADD COLUMN c DEFAULT 5; INSERT INTO t(id,a,b,c) VALUES(50,'x',1,1);",
		"SAVEPOINT s; INSERT INTO t(id,a,b) VALUES(50,'x',1); DELETE FROM t; ROLLBACK TO s; INSERT INTO t(id,a,b) VALUES(51,'x',1);",
		"SAVEPOINT s; DROP TABLE t; CREATE TABLE t(id,a,b); ROLLBACK TO s;",
		"INSERT INTO t(id,a,b) VALUES(50,'x',1); ALTER TABLE t RENAME COLUMN b TO bb;",
		"INSERT INTO t(id,a,b) VALUES(3,'three',3); SAVEPOINT s; DELETE FROM t WHERE id=1; INSERT INTO t(id,a,b) VALUES(1,'one',x'00ff'); ROLLBACK TO s;",
		"INSERT INTO t(id,a,b) VALUES(3,'three',3); SAVEPOINT s1; INSERT INTO t(id,a,b) VALUES(4,'four',4); SAVEPOINT s2; DELETE FROM t WHERE id=1; INSERT INTO t(id,a,b) VALUES(1,'one',x'00ff'); ROLLBACK TO s2; DELETE FROM t WHERE id=2; INSERT INTO t(id,a,b) VALUES(2,'two',NULL); ROLLBACK TO s1;",
		"INSERT INTO t(id,a,b) VALUES(3,'three',3); SAVEPOINT s; REPLACE INTO t(id,a,b) VALUES(1,'one',x'00ff'); ROLLBACK TO s;",
		"INSERT INTO t(id,a,b) VALUES(9223372036854775807,'max',1),(-9223372036854775808,'min',2);",
	} {
		for _, destroy := range []string{"DELETE FROM t", "UPDATE t SET a='changed'", "DROP TABLE t"} {
			for shape, create := range shapes {
				t.Run(fmt.Sprintf("%s/%s/%s", shape, before, destroy), func(t *testing.T) {
					h := graphHost(t)
					invoke(t, h, "seed", 0, "", mainPath, create+"; INSERT INTO t(id,a,b) VALUES(1,'one',x'00ff'),(2,'two',NULL),(7,'seven',1.5)")
					var saved bytes.Buffer
					_, err := Run(t.Context(), Invocation{Args: []string{"-readonly", mainPath, dump}, Broker: h, Budget: h, Stdout: &saved})
					testutil.FailErr(t, "dump", err)
					invoke(t, h, "change", 0, "", mainPath, "BEGIN;"+before+destroy+"; COMMIT;")
					undo(t, h, "undo", 3)
					invoke(t, h, "restored", 0, saved.String(), "-readonly", mainPath, dump)
				})
			}
		}
	}

	const shadowedDump = `SELECT sql FROM sqlite_schema WHERE tbl_name='t' ORDER BY name; SELECT "rowid",typeof("rowid"),"_rowid_",quote("oid") FROM t ORDER BY "rowid","_rowid_",quote("oid");`
	for _, before := range []string{
		"",
		"INSERT INTO t VALUES(1,'one',x'00ff'),(3,'three',3);",
		"SAVEPOINT s; INSERT INTO t VALUES(1,'one',x'00ff'); ROLLBACK TO s; INSERT INTO t VALUES(4,'four',4);",
		`INSERT INTO t VALUES(3,'three',3); SAVEPOINT s; DELETE FROM t WHERE "rowid"=1; INSERT INTO t VALUES(1,'one',x'00ff'); ROLLBACK TO s;`,
	} {
		for _, destroy := range []string{"DELETE FROM t", `UPDATE t SET "_rowid_"='changed'`, "DROP TABLE t"} {
			t.Run(fmt.Sprintf("shadowed_rowid/%s/%s", before, destroy), func(t *testing.T) {
				h := graphHost(t)
				invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE t(rowid, _rowid_, oid); INSERT INTO t VALUES(1,'one',x'00ff'),(1,'one',x'00ff'),(2,'two',NULL)")
				var saved bytes.Buffer
				_, err := Run(t.Context(), Invocation{Args: []string{"-readonly", mainPath, shadowedDump}, Broker: h, Budget: h, Stdout: &saved})
				testutil.FailErr(t, "dump", err)
				invoke(t, h, "change", 0, "", mainPath, "BEGIN;"+before+destroy+"; COMMIT;")
				undo(t, h, "undo", 3)
				invoke(t, h, "restored", 0, saved.String(), "-readonly", mainPath, shadowedDump)
			})
		}
	}
}

// Appended-row tracking shares one 1 MiB budget across all tables in a
// transaction, and rolling back to a savepoint clears any overflow past it.
func TestUndoAppendsLimitSharedAcrossTables(t *testing.T) {
	const setup = `
		CREATE TABLE t1(k TEXT PRIMARY KEY) WITHOUT ROWID;
		CREATE TABLE t2(k TEXT PRIMARY KEY) WITHOUT ROWID;
		CREATE TABLE t3(k TEXT PRIMARY KEY) WITHOUT ROWID;
		INSERT INTO t1 VALUES('seed1');
		INSERT INTO t2 VALUES('seed2');
		INSERT INTO t3 VALUES('seed3');`
	// Each table adds 100 keys of ~4 KiB (~404 KiB each: below 1 MiB alone,
	// above 1 MiB across all three tables together).
	fill := func(table string) string {
		return fmt.Sprintf("WITH RECURSIVE seq(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM seq WHERE i<100) INSERT INTO %s SELECT printf('%%04d',i)||hex(zeroblob(2000)) FROM seq;", table)
	}

	t.Run("combined overflow fails destructive capture", func(t *testing.T) {
		h := graphHost(t)
		invoke(t, h, "seed", 0, "", mainPath, "BEGIN;"+setup+"COMMIT;")
		_, err := Run(t.Context(), Invocation{
			Args:        []string{mainPath, "BEGIN;" + fill("t1") + fill("t2") + fill("t3") + "DELETE FROM t1; COMMIT;"},
			Broker:      h,
			Budget:      h,
			AdmitWrite:  func(context.Context, Write) error { return nil },
			OperationID: "overflow",
		})
		if Kind(err) != BudgetExceeded {
			t.Fatalf("combined overflow err = %v (kind %s), want %s", err, Kind(err), BudgetExceeded)
		}
	})

	t.Run("savepoint rollback clears overflow", func(t *testing.T) {
		h := graphHost(t)
		invoke(t, h, "seed", 0, "", mainPath, "BEGIN;"+setup+"COMMIT;")
		r := invoke(t, h, "change", 0, "", mainPath, "BEGIN;"+fill("t1")+fill("t2")+"SAVEPOINT s;"+fill("t3")+"ROLLBACK TO s; DELETE FROM t1; COMMIT;")
		undo(t, h, "undo", r.Commits[len(r.Commits)-1].Generation)
		invoke(t, h, "restored", 0, "seed1\n", "-readonly", mainPath, "SELECT k FROM t1 ORDER BY k")
	})
}

// A transaction that takes nothing saved away leaves the undo of the one
// before it, and a table it created has no earlier state to return to.
func TestUndoIgnoresWhatWasNeverSaved(t *testing.T) {
	for name, tc := range map[string]struct {
		text string
		want string
	}{
		"created":          {"BEGIN; CREATE TABLE u(n); INSERT INTO u VALUES(1); DELETE FROM u; COMMIT;", "1\n0\n1\n"},
		"empty before":     {"BEGIN; INSERT INTO e VALUES(1); DELETE FROM e; COMMIT;", "1\n0\n1\n"},
		"created, renamed": {"BEGIN; CREATE TABLE u(n); INSERT INTO u VALUES(1); ALTER TABLE u RENAME TO v; DELETE FROM v; COMMIT;", "1\n0\n1\n"},
		"hidden rowid append": {
			"BEGIN; INSERT INTO h VALUES(2,'two',2); COMMIT;",
			"1\n0\n2\n",
		},
		"hidden rowid append after rolled-back delete": {
			"BEGIN; SAVEPOINT s; INSERT INTO h VALUES(2,'two',2); DELETE FROM h; ROLLBACK TO s; INSERT INTO h VALUES(3,'three',3); COMMIT;",
			"1\n0\n2\n",
		},
		"hidden rowid precautionary copy across rolled-back delete": {
			"BEGIN; INSERT INTO h VALUES(2,'two',2); SAVEPOINT s; DELETE FROM h; ROLLBACK TO s; COMMIT;",
			"1\n0\n2\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := graphHost(t)
			invoke(t, h, "seed", 0, "", mainPath, "BEGIN; CREATE TABLE t(n); CREATE TABLE e(n); CREATE TABLE h(rowid, _rowid_, oid); INSERT INTO t VALUES(1); INSERT INTO h VALUES(1,'one',1); COMMIT;")
			invoke(t, h, "lose", 0, "", mainPath, "DELETE FROM t")
			invoke(t, h, "later", 0, "", mainPath, tc.text)
			undo(t, h, "undo", 3)
			invoke(t, h, "restored", 0, tc.want, mainPath, "SELECT * FROM t; SELECT count(*) FROM e; SELECT count(*) FROM h")
		})
	}
}

// Rows return under the name their table had. The later name stays.
func TestUndoAfterRename(t *testing.T) {
	for _, tc := range []struct {
		text       string
		generation int64
	}{
		{"BEGIN; INSERT INTO t VALUES(2); ALTER TABLE t RENAME TO u; DELETE FROM u; COMMIT;", 2},
		{"DELETE FROM t; ALTER TABLE t RENAME TO u;", 3},
		{"BEGIN; DELETE FROM t; INSERT INTO t VALUES(2); ALTER TABLE t RENAME TO u; DELETE FROM u; COMMIT;", 2},
	} {
		h := graphHost(t)
		invoke(t, h, "seed", 0, "", mainPath, "BEGIN; CREATE TABLE t(n); INSERT INTO t VALUES(1); COMMIT;")
		invoke(t, h, "change", 0, "", mainPath, tc.text)
		undo(t, h, "undo", tc.generation)
		invoke(t, h, "restored", 0, "1\n0\n", mainPath, "SELECT * FROM t; SELECT count(*) FROM u")
	}

	for name, text := range map[string]string{
		"empty renamed away":                          "BEGIN; ALTER TABLE e RENAME TO spare; ALTER TABLE t RENAME TO e; DELETE FROM e; COMMIT;",
		"empty renamed away after savepoint rollback": "BEGIN; SAVEPOINT s; ALTER TABLE e RENAME TO spare; ALTER TABLE t RENAME TO e; DELETE FROM e; ROLLBACK TO s; ALTER TABLE e RENAME TO spare; ALTER TABLE t RENAME TO e; DELETE FROM e; COMMIT;",
		"rename rolled back before delete":            "BEGIN; SAVEPOINT s; ALTER TABLE e RENAME TO spare; ALTER TABLE t RENAME TO e; ROLLBACK TO s; DELETE FROM t; COMMIT;",
	} {
		t.Run(name, func(t *testing.T) {
			h := graphHost(t)
			invoke(t, h, "seed", 0, "", mainPath, "BEGIN; CREATE TABLE t(n); CREATE TABLE e(n); INSERT INTO t VALUES(1); COMMIT;")
			invoke(t, h, "change", 0, "", mainPath, text)
			undo(t, h, "undo", 2)
			invoke(t, h, "restored", 0, "1\n0\n", mainPath, "SELECT * FROM t; SELECT count(*) FROM e")
		})
	}
}

// Every table the host allows can be changed, restored and exported.
func TestWidestTableCanBeSaved(t *testing.T) {
	h := graphHost(t)
	columns := make([]string, hardening.MaxColumns)
	for i := range columns {
		columns[i] = fmt.Sprintf("n%d", i)
	}
	invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE w("+strings.Join(columns, ",")+"); INSERT INTO w(rowid,n0,n511) VALUES(12,'first','last')")
	var image bytes.Buffer
	key := [32]byte{1}
	_, err := Export(t.Context(), transferOwner(h, "export", mainPath), "w", &image, key)
	testutil.FailErr(t, "export", err)
	invoke(t, h, "change", 0, "", mainPath, "UPDATE w SET n0='changed'; ")
	undo(t, h, "undo", 3)
	invoke(t, h, "restored", 0, "12|first|last\n", mainPath, "SELECT rowid,n0,n511 FROM w")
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

	// Roll back both an appended saved row and a temp-table fill inside one
	// savepoint, then run a later deletion: undo restores the pre-transaction
	// rows cleanly.
	invoke(t, h, "savepoint-delete", 0, "", mainPath,
		"BEGIN; CREATE TEMP TABLE hold(id INTEGER); "+
			"SAVEPOINT s; INSERT INTO t VALUES(3,'three'); INSERT INTO hold SELECT id FROM t; ROLLBACK TO s; RELEASE s; "+
			"DELETE FROM t WHERE id=1; COMMIT;")
	undo(t, h, "undo", 3)
	invoke(t, h, "restored", 0, "1|one\n2|two\n", "-readonly", mainPath, "SELECT id, a FROM t ORDER BY id")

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
		AdmitWrite:  admitAll,
	})
	var stop *StatementError
	if !errors.As(err, &stop) {
		t.Fatalf("expected StatementError, got %v", err)
	}
	if stop.Resume == nil || stop.Resume.Lost.TempRows {
		t.Fatalf("resume = %+v, want TempRows=false after savepoint rollback", stop.Resume)
	}
}
