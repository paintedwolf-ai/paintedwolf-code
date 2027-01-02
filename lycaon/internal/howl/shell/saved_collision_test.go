package shell

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A stored database created before a host relation (such as lines) was added
// may already hold a saved table with that name. Both read-only and writable
// opens preserve the saved table without data loss, and once the user renames
// or drops it the host relation is installed automatically.
func TestSavedTableCollidingWithCodeTablePreservesData(t *testing.T) {
	for _, tableName := range []string{"lines", "files"} {
		t.Run(tableName, func(t *testing.T) {
			h := graphHost(t)
			// Fresh database still refuses creating a new saved table with a reserved name.
			invoke(t, h, "refuse-new", 1, "", mainPath, "CREATE TABLE "+tableName+"(note TEXT)")

			// Seed a valid stored database, then simulate a pre-existing saved table
			// created by an earlier host before the code table existed.
			invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE other(x INTEGER); INSERT INTO other VALUES(1)")
			s, err := openWorkspace(t.Context(), Invocation{Broker: h, Budget: h}, mainPath, false)
			testutil.FailErr(t, "open", err)
			dbPath := s.store.leases["main"].Path
			testutil.FailErr(t, "close", s.close(context.WithoutCancel(t.Context())))

			raw, err := sql.Open("sqlite", dbPath)
			testutil.FailErr(t, "open raw sqlite", err)
			_, err = raw.ExecContext(t.Context(),
				"DROP TABLE main."+tableName+";"+
					"CREATE TABLE main."+tableName+"(note TEXT);"+
					"INSERT INTO main."+tableName+" VALUES('kept-before-upgrade');"+
					"INSERT INTO main.howl_objects(name,kind,generation,evidence) VALUES('"+tableName+"','table',1,'[{\"Root\":\"r1\",\"Relation\":\"workspace\"}]');")
			testutil.FailErr(t, "simulate legacy saved table", errors.Join(err, raw.Close()))

			// 1. Read-only open succeeds and reads the saved table intact.
			invoke(t, h, "ro-read", 0, "kept-before-upgrade\n", "-readonly", mainPath, "SELECT note FROM "+tableName)

			// 2. Writable open succeeds, preserves data, and allows updates.
			invoke(t, h, "rw-update", 0, "kept-before-upgrade\nsecond-row\n", mainPath,
				"INSERT INTO "+tableName+" VALUES('second-row'); SELECT note FROM "+tableName+" ORDER BY rowid")

			// 3. Renaming the saved table preserves its data and allows the next
			// writable open to install the host virtual table.
			invoke(t, h, "rename", 0, "", mainPath, "ALTER TABLE "+tableName+" RENAME TO legacy_"+tableName)
			invoke(t, h, "check-renamed", 0, "kept-before-upgrade\nsecond-row\n", "-readonly", mainPath,
				"SELECT note FROM legacy_"+tableName+" ORDER BY rowid")

			// Next writable open refreshes derived layout and installs the host virtual table.
			invoke(t, h, "refresh", 0, "", mainPath, "INSERT INTO other VALUES(2)")
			// Verify the host virtual table is now present in sqlite_schema.
			s2, err := openWorkspace(t.Context(), Invocation{Broker: h, Budget: h}, mainPath, true)
			testutil.FailErr(t, "reopen", err)
			var ddl string
			err = s2.store.c.QueryRowContext(t.Context(), "SELECT sql FROM main.sqlite_schema WHERE name=?", tableName).Scan(&ddl)
			testutil.FailErr(t, "check restored virtual table", errors.Join(err, s2.close(context.WithoutCancel(t.Context()))))
			if ddl != "CREATE VIRTUAL TABLE "+tableName+" USING howl_graph" {
				t.Fatalf("restored %s ddl = %q, want virtual table", tableName, ddl)
			}
		})
	}
}
