package workspace

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/testutil"
)

// saveChat creates one chat folder whose ledger records the named databases.
func saveChat(t *testing.T, dir string, databases ...string) {
	t.Helper()
	testutil.FailErr(t, "chat folder", os.MkdirAll(dir, 0o700))
	ledger, err := openLedger(t.Context(), dir, "rwc")
	testutil.FailErr(t, "ledger", err)
	defer func() { _ = ledger.Close() }()
	_, err = OpenLedger(t.Context(), ledger)
	testutil.FailErr(t, "ledger tables", err)
	for _, name := range databases {
		_, err := ledger.ExecContext(t.Context(), "INSERT INTO activations VALUES(?,1)", name)
		testutil.FailErr(t, "record database", err)
		savedRows(t, filepath.Join(dir, name+".sqlite"), "CREATE TABLE saved(value); INSERT INTO saved VALUES('"+name+"')")
	}
}

// savedRows runs a statement if there is one and reads what the file holds.
func savedRows(t *testing.T, path, statement string) []string {
	t.Helper()
	db := openSaved(t, path)
	defer func() { testutil.FailErr(t, "close "+path, db.Close()) }()
	if statement != "" {
		_, err := db.ExecContext(t.Context(), statement)
		testutil.FailErr(t, "write "+path, err)
	}
	rows, err := db.QueryContext(t.Context(), "SELECT value FROM saved ORDER BY rowid")
	testutil.FailErr(t, "read "+path, err)
	defer func() { _ = rows.Close() }()
	var values []string
	for rows.Next() {
		var value string
		testutil.FailErr(t, "row", rows.Scan(&value))
		values = append(values, value)
	}
	testutil.FailErr(t, "rows", rows.Err())
	return values
}

func openSaved(t *testing.T, path string) *sql.DB {
	t.Helper()
	uri, err := sqlconn.FileURI(path)
	testutil.FailErr(t, "database address", err)
	db, err := sql.Open("sqlite", uri.String())
	testutil.FailErr(t, "open database", err)
	db.SetMaxOpenConns(1)
	return db
}

func copySaved(ctx context.Context, source, destination string) (map[string]bool, error) {
	files := map[string]bool{}
	err := CopySaved(ctx, source, destination, func(path string) error {
		rel, err := filepath.Rel(destination, path)
		files[rel] = true
		return err
	})
	return files, err
}

func TestCopyHoldsWhatItsLedgerRecords(t *testing.T) {
	source, destination := t.TempDir(), t.TempDir()
	saveChat(t, filepath.Join(source, "one"), "a", "b")
	saveChat(t, filepath.Join(source, "two"), "c")
	savedRows(t, filepath.Join(source, "two", "unrecorded.sqlite"), "CREATE TABLE saved(value)")
	testutil.FailErr(t, "folder without a ledger", os.Mkdir(filepath.Join(source, "empty"), 0o700))

	files, err := copySaved(t.Context(), source, destination)
	testutil.FailErr(t, "copy", err)
	want := map[string]bool{"one/bindings.sqlite": true, "one/a.sqlite": true, "one/b.sqlite": true, "two/bindings.sqlite": true, "two/c.sqlite": true}
	if !maps.Equal(files, want) {
		t.Fatalf("copied %v, want %v", files, want)
	}
	for _, name := range []string{"one/a", "one/b", "two/c"} {
		if got := savedRows(t, filepath.Join(destination, name+".sqlite"), ""); !slices.Equal(got, []string{filepath.Base(name)}) {
			t.Errorf("%s holds %v", name, got)
		}
	}
	if files, err := copySaved(t.Context(), filepath.Join(source, "missing"), destination); err != nil || len(files) != 0 {
		t.Fatalf("copy without saved investigations = %v, %v", files, err)
	}
}

func TestCopyAndWriteExcludeEachOther(t *testing.T) {
	source, destination := t.TempDir(), t.TempDir()
	chat := filepath.Join(source, "chat")
	saveChat(t, chat, "a")
	path := filepath.Join(chat, "a.sqlite")

	d := NewDirectory(chat, nil)
	release, err := d.acquire(t.Context(), "a")
	testutil.FailErr(t, "begin write", err)
	db := openSaved(t, path)
	defer func() { _ = db.Close() }()
	_, err = db.ExecContext(t.Context(), "BEGIN EXCLUSIVE; INSERT INTO saved VALUES('second')")
	testutil.FailErr(t, "write", err)

	type result struct {
		files map[string]bool
		err   error
	}
	done := make(chan result, 1)
	go func() {
		files, err := copySaved(t.Context(), source, destination)
		done <- result{files, err}
	}()
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := copySaved(canceled, source, t.TempDir()); !errors.Is(err, context.Canceled) {
		t.Fatalf("a canceled copy = %v", err)
	}
	_, err = db.ExecContext(t.Context(), "COMMIT")
	testutil.FailErr(t, "commit during a copy", err)
	release()
	copied := <-done
	testutil.FailErr(t, "copy after the write", copied.err)
	if got := savedRows(t, filepath.Join(destination, "chat", "a.sqlite"), ""); !slices.Equal(got, []string{"a", "second"}) {
		t.Fatalf("copy holds %v", got)
	}

	free, err := claimFile(t.Context(), path, true)
	testutil.FailErr(t, "copy in progress", err)
	acquired := make(chan error, 1)
	go func() {
		release, err := NewDirectory(chat, nil).acquire(t.Context(), "a")
		if err == nil {
			release()
		}
		acquired <- err
	}()
	free()
	testutil.FailErr(t, "write after a copy", <-acquired)

	free, err = claimFile(t.Context(), filepath.Join(chat, ledgerName), true)
	testutil.FailErr(t, "ledger copy in progress", err)
	defer free()
	for mode, want := range map[string]error{"ro": nil, "rw": context.Canceled, "rwc": context.Canceled} {
		ran := false
		if err := d.inTurn(canceled, mode, func() error { ran = true; return nil }); !errors.Is(err, want) || ran != (want == nil) {
			t.Errorf("%s during a copy of the ledger: ran %t, %v", mode, ran, err)
		}
	}
}

func TestCopyKeepsDamagedFiles(t *testing.T) {
	damage := bytes.Repeat([]byte("not a database "), 512)
	for _, name := range []string{"a.sqlite", ledgerName} {
		t.Run(name, func(t *testing.T) {
			source, destination := t.TempDir(), t.TempDir()
			saveChat(t, filepath.Join(source, "chat"), "a", "b")
			saveChat(t, filepath.Join(source, "other"), "c")
			testutil.FailErr(t, "damage", os.WriteFile(filepath.Join(source, "chat", name), damage, 0o600))
			_, err := copySaved(t.Context(), source, destination)
			testutil.FailErr(t, "copy beside damage", err)
			got, err := os.ReadFile(filepath.Join(destination, "chat", name))
			testutil.FailErr(t, "read damaged copy", err)
			if !bytes.Equal(got, damage) {
				t.Error("the damaged file changed")
			}
			for _, intact := range []string{"chat/b", "other/c"} {
				if got := savedRows(t, filepath.Join(destination, intact+".sqlite"), ""); !slices.Equal(got, []string{filepath.Base(intact)}) {
					t.Errorf("%s holds %v", intact, got)
				}
			}
		})
	}
}
