package workspace

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/testutil"
)

const sameWidthForeignLedgerSQL = `
CREATE TABLE activations (owner TEXT PRIMARY KEY, ready INTEGER NOT NULL CHECK(ready IN (0,1)));
CREATE TABLE namespaces (scope TEXT PRIMARY KEY, name TEXT NOT NULL);
CREATE TABLE generations (scope TEXT PRIMARY KEY, epoch INTEGER NOT NULL);
CREATE TABLE reservations (scope TEXT NOT NULL, name TEXT COLLATE NOCASE NOT NULL, owner TEXT NOT NULL, PRIMARY KEY(scope,name));
CREATE TABLE incarnations (scope TEXT NOT NULL, owner TEXT NOT NULL, retired INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(scope,owner));
INSERT INTO activations VALUES('a', 1);
INSERT INTO namespaces VALUES('legacy-scope', 'db');
INSERT INTO generations VALUES('legacy-scope', 1);
INSERT INTO reservations VALUES('legacy-scope', 'src.db', 'legacy-holder');
INSERT INTO incarnations VALUES('legacy-scope', 'legacy-holder', 0);
`

const incompleteForeignLedgerSQL = `
CREATE TABLE activations (database_key TEXT PRIMARY KEY, ready INTEGER NOT NULL CHECK(ready IN (0,1)));
INSERT INTO activations VALUES('c', 1);
`

const differentCollationLedgerSQL = `
CREATE TABLE activations (database_key TEXT PRIMARY KEY, ready INTEGER NOT NULL CHECK(ready IN (0,1)));
CREATE TABLE namespaces (scope TEXT PRIMARY KEY, name TEXT NOT NULL);
CREATE TABLE generations (scope TEXT PRIMARY KEY, epoch INTEGER NOT NULL);
CREATE TABLE reservations (scope TEXT NOT NULL, name TEXT NOT NULL, holder TEXT NOT NULL, PRIMARY KEY(scope, name));
CREATE TABLE incarnations (scope TEXT NOT NULL, holder TEXT NOT NULL, retired INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(scope, holder));
INSERT INTO activations VALUES('e', 1);
`

const extraUniqueLedgerSQL = `
CREATE TABLE activations (database_key TEXT PRIMARY KEY, ready INTEGER NOT NULL CHECK(ready IN (0,1)));
CREATE TABLE namespaces (scope TEXT PRIMARY KEY, name TEXT NOT NULL);
CREATE TABLE generations (scope TEXT PRIMARY KEY, epoch INTEGER NOT NULL);
CREATE TABLE reservations (scope TEXT NOT NULL, name TEXT COLLATE NOCASE NOT NULL, holder TEXT NOT NULL, PRIMARY KEY(scope, name), UNIQUE(scope));
CREATE TABLE incarnations (scope TEXT NOT NULL, holder TEXT NOT NULL, retired INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(scope, holder));
INSERT INTO activations VALUES('g', 1);
`

const missingCheckLedgerSQL = `
CREATE TABLE activations (database_key TEXT PRIMARY KEY, ready INTEGER NOT NULL);
CREATE TABLE namespaces (scope TEXT PRIMARY KEY, name TEXT NOT NULL);
CREATE TABLE generations (scope TEXT PRIMARY KEY, epoch INTEGER NOT NULL);
CREATE TABLE reservations (scope TEXT NOT NULL, name TEXT COLLATE NOCASE NOT NULL, holder TEXT NOT NULL, PRIMARY KEY(scope, name));
CREATE TABLE incarnations (scope TEXT NOT NULL, holder TEXT NOT NULL, retired INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(scope, holder));
INSERT INTO activations VALUES('i', 1);
`

func writeForeignLedger(t *testing.T, dir, ddl string) string {
	t.Helper()
	testutil.FailErr(t, "create chat folder", os.MkdirAll(dir, 0o700))
	path := filepath.Join(dir, ledgerName)
	db := openSaved(t, path)
	_, err := db.ExecContext(t.Context(), ddl)
	testutil.FailErr(t, "seed foreign ledger", errors.Join(err, db.Close()))
	testutil.FailErr(t, "chmod foreign ledger", os.Chmod(path, 0o600))
	return path
}

func TestForeignLedgerRefusedUnchangedForTransfersAndUse(t *testing.T) {
	ctx := t.Context()
	cases := map[string]func(t *testing.T, dir string) string{
		"same-width changed columns": func(t *testing.T, dir string) string {
			return writeForeignLedger(t, dir, sameWidthForeignLedgerSQL)
		},
		"incomplete table set": func(t *testing.T, dir string) string {
			return writeForeignLedger(t, dir, incompleteForeignLedgerSQL)
		},
		"extra table": func(t *testing.T, dir string) string {
			testutil.FailErr(t, "create chat folder", os.MkdirAll(dir, 0o700))
			testutil.FailErr(t, "create ledger", createLedger(ctx, dir))
			path := filepath.Join(dir, ledgerName)
			db := openSaved(t, path)
			_, err := db.ExecContext(ctx, "CREATE TABLE extra_metadata (id INTEGER PRIMARY KEY)")
			testutil.FailErr(t, "add extra table", errors.Join(err, db.Close()))
			return path
		},
		"different collation": func(t *testing.T, dir string) string {
			return writeForeignLedger(t, dir, differentCollationLedgerSQL)
		},
		"extra unique constraint": func(t *testing.T, dir string) string {
			return writeForeignLedger(t, dir, extraUniqueLedgerSQL)
		},
		"missing check constraint": func(t *testing.T, dir string) string {
			return writeForeignLedger(t, dir, missingCheckLedgerSQL)
		},
		"sqliteX prefix extra table": func(t *testing.T, dir string) string {
			testutil.FailErr(t, "create chat folder", os.MkdirAll(dir, 0o700))
			testutil.FailErr(t, "create ledger", createLedger(ctx, dir))
			path := filepath.Join(dir, ledgerName)
			db := openSaved(t, path)
			_, err := db.ExecContext(ctx, "CREATE TABLE sqliteX_extra (id INTEGER PRIMARY KEY)")
			testutil.FailErr(t, "add sqliteX_extra table", errors.Join(err, db.Close()))
			return path
		},
	}

	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := setup(t, dir)
			before, err := os.ReadFile(path)
			testutil.FailErr(t, "read initial ledger", err)
			assertUnchanged := func(step string) {
				t.Helper()
				after, err := os.ReadFile(path)
				testutil.FailErr(t, "read ledger after "+step, err)
				if !bytes.Equal(before, after) {
					t.Fatalf("%s modified foreign ledger bytes", step)
				}
			}

			// 1. RestoreDirectory must refuse with Recovery and leave the file untouched.
			if _, err := RestoreDirectory(ctx, dir, "project", "chat"); shell.Kind(err) != shell.Recovery {
				t.Fatalf("RestoreDirectory = %v (kind %q), want Recovery", err, shell.Kind(err))
			}
			assertUnchanged("RestoreDirectory")

			// 2. OpenLedger on the foreign handle must refuse with Recovery and leave the file untouched.
			raw := openSaved(t, path)
			_, err = OpenLedger(ctx, raw)
			testutil.FailErr(t, "close raw ledger", raw.Close())
			if shell.Kind(err) != shell.Recovery {
				t.Fatalf("OpenLedger = %v (kind %q), want Recovery", err, shell.Kind(err))
			}
			assertUnchanged("OpenLedger")

			// 3. Directory.Capture (load transfer durable -> main) must refuse with Recovery.
			d := NewDirectory(dir, nil)
			err = openChat(t, d)
			testutil.FailErr(t, "close directory after load", d.Close())
			if shell.Kind(err) != shell.Recovery {
				t.Fatalf("Directory.Capture = %v (kind %q), want Recovery", err, shell.Kind(err))
			}
			assertUnchanged("Directory.Capture")

			// 4. Write transfer (copyNames main -> durable) must refuse with Recovery and zero partial writes.
			mem, err := memoryDB()
			testutil.FailErr(t, "memory db", err)
			defer func() { _ = mem.Close() }()
			memLedger, err := OpenLedger(ctx, mem)
			testutil.FailErr(t, "open memory ledger", err)
			_, err = memLedger.resolve(ctx, Inventory{
				Scope: Scope{Project: "project", Session: "chat", Actor: "coordinator"},
				Roots: []Root{{ID: "r1", Label: "src", Authority: "v1", Visible: true}},
			})
			testutil.FailErr(t, "populate memory ledger", err)
			writerDir := NewDirectory(dir, nil)
			if err := writerDir.transfer(ctx, mem, false); shell.Kind(err) != shell.Recovery {
				t.Fatalf("transfer(main->durable) = %v (kind %q), want Recovery", err, shell.Kind(err))
			}
			assertUnchanged("transfer(main->durable)")

			// 5. Broker activate (ro and rw) must refuse with Recovery and leave the file untouched.
			info, err := os.Lstat(dir)
			testutil.FailErr(t, "stat dir", err)
			stored, err := os.Lstat(path)
			testutil.FailErr(t, "stat ledger", err)
			brokerDir := NewDirectory(dir, nil)
			brokerDir.info = info
			brokerDir.stored = stored
			brokerDir.ledger = memLedger
			area, err := New(retirementInventory{Inventory{
				Scope: Scope{Project: "project", Session: "chat", Actor: "coordinator"},
				Roots: []Root{{ID: "r1", Label: "src", Authority: "v1", Visible: true}},
			}}, memLedger, Scope{Project: "project", Session: "chat", Actor: "coordinator"})
			testutil.FailErr(t, "new area", err)
			area.directory = brokerDir
			b := &broker{frame: &Frame{area: area}, disk: true}
			for _, ro := range []bool{true, false} {
				lease := &shell.Lease{RootID: "some-key", ReadOnly: ro}
				done, err := b.activate(ctx, lease)
				if err == nil {
					done()
				}
				if shell.Kind(err) != shell.Recovery {
					t.Fatalf("broker.activate(ro=%t) = %v (kind %q), want Recovery", ro, err, shell.Kind(err))
				}
				assertUnchanged("broker.activate")
			}
		})
	}
}

func TestCopySavedPreservesForeignLedgerAndEligibleImagesAlongsideHealthyChat(t *testing.T) {
	ctx := t.Context()
	source, destination := t.TempDir(), t.TempDir()

	// Foreign chat with same-width changed columns ("owner" instead of "database_key"/"holder").
	foreignSameWidth := filepath.Join(source, "foreign-same-width")
	writeForeignLedger(t, foreignSameWidth, sameWidthForeignLedgerSQL)
	savedRows(t, filepath.Join(foreignSameWidth, "a.sqlite"), "CREATE TABLE saved(value); INSERT INTO saved VALUES('a')")
	savedRows(t, filepath.Join(foreignSameWidth, "b.sqlite"), "CREATE TABLE saved(value); INSERT INTO saved VALUES('b')")

	// Foreign chat with incomplete schema (only activations table recording "c", not "d").
	foreignIncomplete := filepath.Join(source, "foreign-incomplete")
	writeForeignLedger(t, foreignIncomplete, incompleteForeignLedgerSQL)
	savedRows(t, filepath.Join(foreignIncomplete, "c.sqlite"), "CREATE TABLE saved(value); INSERT INTO saved VALUES('c')")
	savedRows(t, filepath.Join(foreignIncomplete, "d.sqlite"), "CREATE TABLE saved(value); INSERT INTO saved VALUES('d')")

	// Foreign chat with different collation (missing COLLATE NOCASE, recording "e", not "f").
	foreignCollation := filepath.Join(source, "foreign-collation")
	writeForeignLedger(t, foreignCollation, differentCollationLedgerSQL)
	savedRows(t, filepath.Join(foreignCollation, "e.sqlite"), "CREATE TABLE saved(value); INSERT INTO saved VALUES('e')")
	savedRows(t, filepath.Join(foreignCollation, "f.sqlite"), "CREATE TABLE saved(value); INSERT INTO saved VALUES('f')")

	// Foreign chat with extra UNIQUE(scope) constraint (recording "g", not "h").
	foreignUnique := filepath.Join(source, "foreign-unique")
	writeForeignLedger(t, foreignUnique, extraUniqueLedgerSQL)
	savedRows(t, filepath.Join(foreignUnique, "g.sqlite"), "CREATE TABLE saved(value); INSERT INTO saved VALUES('g')")
	savedRows(t, filepath.Join(foreignUnique, "h.sqlite"), "CREATE TABLE saved(value); INSERT INTO saved VALUES('h')")

	// Foreign chat with missing CHECK constraint (recording "i", not "j").
	foreignCheck := filepath.Join(source, "foreign-check")
	writeForeignLedger(t, foreignCheck, missingCheckLedgerSQL)
	savedRows(t, filepath.Join(foreignCheck, "i.sqlite"), "CREATE TABLE saved(value); INSERT INTO saved VALUES('i')")
	savedRows(t, filepath.Join(foreignCheck, "j.sqlite"), "CREATE TABLE saved(value); INSERT INTO saved VALUES('j')")

	// Foreign chat with extra sqliteX_extra table (recording "k", not "l").
	foreignSQLiteX := filepath.Join(source, "foreign-sqlitex")
	saveChat(t, foreignSQLiteX, "k")
	savedRows(t, filepath.Join(foreignSQLiteX, "l.sqlite"), "CREATE TABLE saved(value); INSERT INTO saved VALUES('l')")
	sxDB := openSaved(t, filepath.Join(foreignSQLiteX, ledgerName))
	_, sxErr := sxDB.ExecContext(ctx, "CREATE TABLE sqliteX_extra (id INTEGER PRIMARY KEY)")
	testutil.FailErr(t, "add sqliteX_extra", errors.Join(sxErr, sxDB.Close()))

	// Healthy chat: normal filtering must still omit unrecorded.sqlite.
	healthy := filepath.Join(source, "healthy")
	saveChat(t, healthy, "kept")
	savedRows(t, filepath.Join(healthy, "unrecorded.sqlite"), "CREATE TABLE saved(value); INSERT INTO saved VALUES('omit')")

	files, err := copySaved(ctx, source, destination)
	testutil.FailErr(t, "copySaved", err)

	want := map[string]bool{
		"foreign-same-width/bindings.sqlite": true,
		"foreign-same-width/a.sqlite":        true,
		"foreign-same-width/b.sqlite":        true,
		"foreign-incomplete/bindings.sqlite": true,
		"foreign-incomplete/c.sqlite":        true,
		"foreign-incomplete/d.sqlite":        true,
		"foreign-collation/bindings.sqlite":  true,
		"foreign-collation/e.sqlite":         true,
		"foreign-collation/f.sqlite":         true,
		"foreign-unique/bindings.sqlite":     true,
		"foreign-unique/g.sqlite":            true,
		"foreign-unique/h.sqlite":            true,
		"foreign-check/bindings.sqlite":      true,
		"foreign-check/i.sqlite":             true,
		"foreign-check/j.sqlite":             true,
		"foreign-sqlitex/bindings.sqlite":    true,
		"foreign-sqlitex/k.sqlite":           true,
		"foreign-sqlitex/l.sqlite":           true,
		"healthy/bindings.sqlite":            true,
		"healthy/kept.sqlite":                true,
	}
	if !maps.Equal(files, want) {
		t.Fatalf("copied %v, want %v", files, want)
	}
	for _, rel := range []string{
		"foreign-same-width/a",
		"foreign-same-width/b",
		"foreign-incomplete/c",
		"foreign-incomplete/d",
		"foreign-collation/e",
		"foreign-collation/f",
		"foreign-unique/g",
		"foreign-unique/h",
		"foreign-check/i",
		"foreign-check/j",
		"foreign-sqlitex/k",
		"foreign-sqlitex/l",
		"healthy/kept",
	} {
		if got := savedRows(t, filepath.Join(destination, rel+".sqlite"), ""); !slices.Equal(got, []string{filepath.Base(rel)}) {
			t.Errorf("%s holds %v", rel, got)
		}
	}
}

func TestActivatedPropagatesReadAndIOFailures(t *testing.T) {
	dir := t.TempDir()
	saveChat(t, dir, "a")
	ledgerPath := filepath.Join(dir, ledgerName)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := activated(canceled, ledgerPath); !errors.Is(err, context.Canceled) {
		t.Fatalf("activated with canceled context = %v, want context.Canceled", err)
	}

	missing := filepath.Join(t.TempDir(), "missing.sqlite")
	if _, err := activated(t.Context(), missing); err == nil || damaged(err) {
		t.Fatalf("activated on missing ledger = %v, want non-damaged read error", err)
	}
}
