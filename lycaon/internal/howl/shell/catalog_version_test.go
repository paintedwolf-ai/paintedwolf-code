package shell

import (
	"bytes"
	"os"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A database whose stored layout this host does not know is refused and left
// as it is, whether the difference is in its version or in its tables.
func TestUnknownLayoutIsRefusedUntouched(t *testing.T) {
	for name, change := range map[string]string{
		"earlier version":  "PRAGMA main.user_version=0",
		"later version":    "PRAGMA main.user_version=2",
		"missing table":    "DROP TABLE main.howl_commits",
		"other table":      "DROP TABLE main.howl_commits;CREATE TABLE main.howl_commits(id TEXT)",
		"unrecorded table": "CREATE TABLE main.stray(precious);INSERT INTO stray VALUES('kept')",
	} {
		t.Run(name, func(t *testing.T) {
			h := fixtureHost(t)
			invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE tasks AS SELECT 31 AS id")
			in := Invocation{Broker: h, Budget: h}
			s, err := openWorkspace(t.Context(), in, mainPath, false)
			testutil.FailErr(t, "open", err)
			path := s.store.leases["main"].Path
			_, err = s.store.c.ExecContext(t.Context(), change)
			testutil.FailErr(t, "change", err)
			testutil.FailErr(t, "close", s.close(t.Context()))
			before, err := os.ReadFile(path)
			testutil.FailErr(t, "read", err)
			for _, readonly := range []bool{true, false} {
				if s, err := openWorkspace(t.Context(), in, mainPath, readonly); Kind(err) != Recovery {
					if s != nil {
						_ = s.close(t.Context())
					}
					t.Fatalf("readonly=%t: %v", readonly, err)
				}
				if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, before) {
					t.Fatalf("readonly=%t changed the file: %v", readonly, err)
				}
			}
		})
	}
}

// The version belongs to the host. No statement changes it.
func TestStatementsCannotSetTheVersion(t *testing.T) {
	h := fixtureHost(t)
	invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE tasks(id)")
	for _, text := range []string{"PRAGMA user_version=0", "PRAGMA main.user_version(0)", "PRAGMA writable_schema=1"} {
		invoke(t, h, "refuse", 1, "", mainPath, text)
		reader, err := OpenReader(t.Context(), Invocation{Args: []string{mainPath}, Broker: h, Budget: h})
		testutil.FailErr(t, "open reader", err)
		if cursor, err := reader.Execute(text, Parameters{}); err == nil {
			_ = cursor.Close()
			t.Fatal(text)
		}
		testutil.FailErr(t, "close reader", reader.Close())
	}
}
