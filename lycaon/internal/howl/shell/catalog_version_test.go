package shell

import (
	"bytes"
	"os"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCatalogMigration(t *testing.T) {
	for _, tc := range []struct{ label, mutation string }{
		{"previous", ""},
		{"newer", "PRAGMA main.user_version=2"},
		{"collision", "CREATE TABLE main.HOWL_AFFECTED(precious);INSERT INTO HOWL_AFFECTED VALUES('preserve')"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			ctx := t.Context()
			h := fixtureHost(t)
			invoke(t, h, "seed", 0, "", mainPath, "BEGIN;CREATE TABLE tasks(id INTEGER PRIMARY KEY,note);INSERT INTO tasks VALUES(31,'keep');CREATE UNIQUE INDEX note ON tasks(note);COMMIT")
			in := Invocation{Broker: h, Budget: h}
			s, err := openWorkspace(ctx, in, mainPath, false)
			testutil.FailErr(t, "open workspace", err)
			path := s.store.leases["main"].Path
			// The previous catalog's tables are unchanged. Remove only the
			// post-baseline addition, retaining the prior user data and receipt.
			if _, err = s.store.c.ExecContext(ctx, "DROP TABLE main.howl_affected;PRAGMA main.user_version=0;"+tc.mutation); err != nil {
				testutil.FailErr(t, "exec context", err)
			}
			if err = s.close(t.Context()); err != nil {
				testutil.FailErr(t, "close", err)
			}
			before, err := os.ReadFile(path)
			testutil.FailErr(t, "read file", err)
			unchanged := func() {
				data, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(data, before) {
					t.Fatal("unexpected catalog change", err)
				}
			}
			if tc.mutation != "" {
				for _, ro := range []bool{true, false} {
					if s, err := openWorkspace(ctx, in, mainPath, ro); err == nil {
						_ = s.close(t.Context())
						t.Fatal("accepted incompatible layout")
					}
					unchanged()
				}
				return
			}
			const lookup = "SELECT id,note FROM tasks INDEXED BY note"
			invoke(t, h, "readonly", 0, "31|keep\n", "-readonly", mainPath, lookup)
			unchanged()
			// Install and fully validate the new catalog but refuse publication.
			// SQLite rolls back the header page and the schema, including rowids.
			in.Broker = limitBroker{h, 1}
			if s, err := openWorkspace(ctx, in, mainPath, false); err == nil || Kind(err) != BudgetExceeded {
				if s != nil {
					_ = s.close(t.Context())
				}
				t.Fatalf("unexpected catalog version result: %v", err)
			}
			unchanged()
			invoke(t, h, "after", 0, "31|keep\n", mainPath, lookup)
			r := invoke(t, h, "update", 0, "", mainPath, "BEGIN;UPDATE tasks SET note='changed';SAVEPOINT undo;UPDATE tasks SET note='ignored';ROLLBACK TO undo;COMMIT")
			if len(r.Commits) != 1 || r.Commits[0].Generation != 2 || r.Commits[0].Affected != 1 || !r.Commits[0].AffectedKnown {
				t.Fatal(r.Commits)
			}
			again := invoke(t, h, "update", 1, "", mainPath, "UPDATE tasks SET note='changed'")
			if len(again.Commits) != 1 || again.Commits[0] != r.Commits[0] {
				t.Fatal(again.Commits)
			}
			old := invoke(t, h, "seed", 1, "", mainPath, "CREATE TABLE tasks(i)")
			if len(old.Commits) != 1 || old.Commits[0].Generation != 1 || old.Commits[0].AffectedKnown {
				t.Fatal(old.Commits)
			}
			for _, q := range []string{"PRAGMA user_version=0", "PRAGMA main.user_version(0)", "PRAGMA writable_schema=1"} {
				invoke(t, h, "refuse", 1, "", mainPath, q)
				reader, err := OpenReader(ctx, Invocation{Args: []string{mainPath}, Broker: h, Budget: h})
				testutil.FailErr(t, "open reader", err)
				if cursor, err := reader.Execute(q, Parameters{}); err == nil {
					_ = cursor.Close()
					t.Fatal(q)
				}
				_ = reader.Close()
			}
			invoke(t, h, "reread", 0, "31|changed\n", "-readonly", mainPath, lookup)
		})
	}
}
