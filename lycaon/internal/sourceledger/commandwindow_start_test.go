package sourceledger

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testutil"
)

var errStoreFailed = errors.New("store failed")

// failingHandle fails one chosen use of the database.
type failingHandle struct {
	db.Handle
	uses, failing atomic.Int64
}

func (h *failingHandle) fails() bool { return h.uses.Add(1) == h.failing.Load() }

func (h *failingHandle) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if h.fails() {
		return nil, errStoreFailed
	}
	return h.Handle.ExecContext(ctx, query, args...)
}

func (h *failingHandle) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if h.fails() {
		return nil, errStoreFailed
	}
	return h.Handle.QueryContext(ctx, query, args...)
}

func (h *failingHandle) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if h.fails() {
		return h.Handle.QueryRowContext(ctx, "SELECT missing FROM no_such_table")
	}
	return h.Handle.QueryRowContext(ctx, query, args...)
}

func (h *failingHandle) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	if h.fails() {
		return nil, errStoreFailed
	}
	return h.Handle.BeginTx(ctx, opts)
}

func (h *failingHandle) BeginReadTx(ctx context.Context) (*sql.Tx, error) {
	if h.fails() {
		return nil, errStoreFailed
	}
	return h.Handle.(db.ReadHandle).BeginReadTx(ctx)
}

// Whichever use of the database fails, a command either has the files it can
// change recorded, inside and beyond the project, or is told that they are not.
func TestAFailedStoreNeverPassesForARecordedStart(t *testing.T) {
	refused := 0
	for failing := int64(1); ; failing++ {
		ledger := openDiskLedger(t)
		outside := outsideDir(t)
		writeRootFile(t, ledger.root, "notes.txt", "before\n")
		writeRootFile(t, outside, "tool.conf", "outside before\n")
		outsideRoot(t, ledger.store, t.Context())
		handle := &failingHandle{Handle: ledger.sqlDB}
		store := New(handle, ledger.contentDir, Timing{})
		setWindowTimer(store.Commands, func() <-chan time.Time { return time.After(0) })
		store.Commands.startQuietWait = 0
		open := func() (*OpenCommandWindow, error) {
			return store.Commands.OpenCommandWindow(t.Context(), CommandWindowInput{
				ProjectID: "p1", Roots: onDiskRoots(ledger.root), Outside: []OutsideRootSpec{{Path: outside}}, ToolName: "command",
			})
		}
		handle.failing.Store(failing)
		window, err := open()
		reached := handle.uses.Load() >= failing
		if err != nil {
			refused++
			var unrecorded *StartNotRecordedError
			if !errors.As(err, &unrecorded) {
				t.Fatalf("use %d failed: %v, want a start that is not recorded", failing, err)
			}
			// Nothing is held for good.
			window, err = open()
			testutil.FailErr(t, "open once the store works", err)
		}
		for _, content := range []string{"before\n", "outside before\n"} {
			if _, err := store.Content.GetSHA(sha(content)); err != nil {
				t.Fatalf("use %d failed, the window opened and %q cannot be restored: %v", failing, content, err)
			}
		}
		testutil.FailErr(t, "close window", window.Close(t.Context()))
		testutil.FailErr(t, "close snapshots", store.Snapshots.Close())
		if !reached {
			break
		}
	}
	if refused == 0 {
		t.Fatal("no failure of the store was reached")
	}
}

// A project file nobody can read is no failure of the host's stores.
func TestAnUnreadableProjectIsNoFailedStore(t *testing.T) {
	for name, damage := range map[string]func(t *testing.T, root string){
		"missing root": func(t *testing.T, root string) { testutil.FailErr(t, "remove root", os.RemoveAll(root)) },
		"unreadable file": func(t *testing.T, root string) {
			writeRootFile(t, root, "locked", "locked\n")
			testutil.FailErr(t, "lock file", os.Chmod(filepath.Join(root, "locked"), 0))
		},
	} {
		t.Run(name, func(t *testing.T) {
			ledger := openDiskLedger(t)
			damage(t, ledger.root)
			_, err := ledger.store.Commands.OpenCommandWindow(t.Context(), CommandWindowInput{ProjectID: "p1", Roots: onDiskRoots(ledger.root), ToolName: "command"})
			var unrecorded *StartNotRecordedError
			var tree *sourcesnapshot.TreeError
			if err != nil && (errors.As(err, &unrecorded) || !errors.As(err, &tree)) {
				t.Fatalf("open = %v, want a failure of the project's files", err)
			}
		})
	}
}
