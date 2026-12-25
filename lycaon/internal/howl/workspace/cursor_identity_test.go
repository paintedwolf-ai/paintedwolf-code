package workspace_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A real SQLite read transaction has already delivered one row. The cursor's
// request channel is the barrier: no second row may escape under a new binding.
func TestHeldCursorIdentity(t *testing.T) {
	for _, attack := range []string{"replacement", "parent", "hardlink", "symlink", "ledger", "journal", "wal", "shm"} {
		t.Run(attack, func(t *testing.T) {
			ctx := t.Context()
			must := func(err error) {
				t.Helper()
				testutil.FailErr(t, "cursor identity", err)
			}
			dir := t.TempDir()
			d := workspace.NewDirectory(dir, nil)
			budget := new(owner)
			defer func() {
				must(d.Close())
				if budget.held != 0 {
					t.Errorf("retained %d", budget.held)
				}
			}()
			r := roots(root("a", "src"))
			f, err := d.Capture(ctx, r, r.Scope)
			must(err)
			entry := f.Entries()[0]
			seed, err := f.ReviewOperand(entry, budget, true)
			must(err)
			seed.OperationID = "seed"
			seed.AdmitWrite = func(context.Context, shell.Write) error { return nil }
			seed.Args = append(seed.Args, "CREATE TABLE task AS SELECT 'first' AS body UNION ALL SELECT 'second'")
			var out bytes.Buffer
			seed.Stdout = &out
			res, err := shell.Run(ctx, seed)
			must(err)
			if len(res.Commits) != 1 {
				t.Fatalf("missing seed commit %+v", res)
			}
			path := filepath.Join(dir, entry.Key+".sqlite")
			read := func(path string) []byte { t.Helper(); b, err := os.ReadFile(path); must(err); return b }
			original := read(path)
			query, err := f.ReviewOperand(entry, budget, false)
			must(err)
			db, err := shell.OpenReader(ctx, query)
			must(err)
			defer db.Close()
			c, err := db.Execute("SELECT body FROM task ORDER BY rowid", shell.Parameters{})
			must(err)
			row, err := c.Next()
			must(err)
			if len(row) != 1 || row[0] != "first" {
				t.Fatal(row)
			}
			neighbor := filepath.Join(t.TempDir(), "neighbor")
			held := path
			var cleanup func()
			move := func(src, dst string) bool {
				err := os.Rename(src, dst)
				if err == nil {
					return true
				}
				// Windows may deny rename while SQLite owns the handle.
				if runtime.GOOS != "windows" || !errors.Is(err, os.ErrPermission) {
					t.Fatalf("unexpected cursor identity result: %v", err)
				}
				next, err := c.Next()
				must(err)
				if len(next) != 1 || next[0] != "second" {
					t.Fatal(next)
				}
				must(c.Close())
				must(db.Close())
				if !bytes.Equal(read(path), original) {
					t.Fatal("denied rename altered source")
				}
				t.Log("OS excluded replacement for live handle")
				return false
			}
			switch attack {
			case "replacement", "symlink":
				if !move(path, neighbor) {
					return
				}
				held = neighbor
				if attack == "symlink" {
					must(os.Symlink(neighbor, path))
				} else {
					must(os.WriteFile(path, original, 0600))
				}
				cleanup = func() { must(os.Remove(path)); must(os.Rename(neighbor, path)) }
			case "parent":
				if !move(dir, neighbor) {
					return
				}
				held = filepath.Join(neighbor, filepath.Base(path))
				must(os.Mkdir(dir, 0700))
				must(os.WriteFile(path, original, 0600))
				cleanup = func() { must(os.Remove(path)); must(os.Remove(dir)); must(os.Rename(neighbor, dir)) }
			case "hardlink", "ledger":
				source := path
				if attack == "ledger" {
					source = filepath.Join(dir, "bindings.sqlite")
				}
				must(os.Link(source, neighbor))
				cleanup = func() { must(os.Remove(neighbor)) }
			default:
				must(os.WriteFile(neighbor, []byte("unowned"), 0600))
				side := path + "-" + attack
				must(os.Link(neighbor, side))
				cleanup = func() { must(os.Remove(side)) }
			}
			defer cleanup()
			// The files changed, not the caller's permission.
			refused := func(err error) bool { return errors.Is(err, workspace.ErrUnreadable) }
			copied := false
			if err := c.Guard(func() error { copied = true; return nil }); !refused(err) || copied {
				t.Error("authorized buffered page")
			}
			next, err := c.Next()
			if !refused(err) || next != nil {
				t.Error("second row escaped stale cursor")
			}
			if err := db.Close(); !refused(err) {
				t.Fatalf("close must recheck the same revoked lease: %v", err)
			}
			if !bytes.Equal(read(held), original) {
				t.Fatal("held image changed")
			}
			if !bytes.Equal(read(path), original) {
				t.Fatal("substitute changed")
			}
			t.Logf("first row delivered, stale page refused, preserved image sha256=%x", sha256.Sum256(original))
		})
	}
}
