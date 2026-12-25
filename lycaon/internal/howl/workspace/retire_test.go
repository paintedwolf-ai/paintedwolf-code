package workspace

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

type retirementInventory struct{ Inventory }

func (r retirementInventory) WithInventory(_ context.Context, visit func(Inventory) error) error {
	return visit(r.Inventory)
}

func TestDirectoryRetirement(t *testing.T) {
	for _, state := range []string{"idle", "capture", "guard", "leases"} {
		t.Run(state, func(t *testing.T) {
			ctx := t.Context()
			d := NewDirectory(t.TempDir(), nil)
			t.Cleanup(func() { testutil.FailErr(t, "close retired directory", d.Close()) })
			r := retirementInventory{Inventory{
				Scope: Scope{Project: "project", Session: "chat", Actor: "coordinator"},
				Roots: []Root{{ID: "one", Label: "One", Authority: "v1", Visible: true}},
			}}
			f, err := d.Capture(ctx, r, r.Scope)
			testutil.FailErr(t, "capture", err)
			db := d.ledger.db
			testutil.FailErr(t, "check live ledger", db.PingContext(ctx))
			retireBusy := func() error {
				if !errors.Is(d.Close(), ErrBusy) {
					t.Fatal("clear crossed active work")
				}
				testutil.FailErr(t, "retire", d.Retire())
				testutil.FailErr(t, "repeat retirement", d.Retire())
				if !errors.Is(d.Close(), ErrBusy) {
					t.Fatal("retirement permitted premature backing removal")
				}
				return db.PingContext(ctx)
			}
			switch state {
			case "idle":
				testutil.FailErr(t, "retire", d.Retire())
			case "capture":
				r.Reserve = func(string) error { return retireBusy() }
				_, err = d.Capture(ctx, r, r.Scope)
				testutil.FailErr(t, "drain capture", err)
			case "guard":
				testutil.FailErr(t, "drain callback", f.Guard(ctx, []string{f.entries[0].Key}, retireBusy))
			case "leases":
				first, err := d.pin(ctx, false)
				testutil.FailErr(t, "first hold", err)
				last, err := d.pin(ctx, false)
				testutil.FailErr(t, "second hold", err)
				testutil.FailErr(t, "hold ledger", retireBusy())
				first()
				testutil.FailErr(t, "remaining hold", db.PingContext(ctx))
				if _, err := f.Visible(ctx); !errors.Is(err, errClosed) {
					t.Fatalf("reused retiring frame: %v", err)
				}
				last()
			}
			if db.PingContext(ctx) == nil {
				t.Fatal("last release retained the SQL pool")
			}
			if _, err := f.Visible(ctx); !errors.Is(err, errClosed) {
				t.Fatalf("reused retired frame: %v", err)
			}
			if _, err := d.Capture(ctx, r, r.Scope); !errors.Is(err, errClosed) {
				t.Fatalf("reopened retired directory: %v", err)
			}
			testutil.FailErr(t, "repeat retirement", d.Retire())
		})
	}
}

// interruptedContext is canceled when it is asked for its channel once too often.
type interruptedContext struct {
	context.Context
	cancel context.CancelFunc
	left   *atomic.Int64
}

func (c interruptedContext) Done() <-chan struct{} {
	if c.left.Add(-1) < 0 {
		c.cancel()
	}
	return c.Context.Done()
}

// A request may be canceled at any point while a chat's names are saved. The
// databases stay open for the next one. With many names a statement is still
// running when the request ends.
func TestCanceledRequestLeavesDatabasesOpen(t *testing.T) {
	d := NewDirectory(t.TempDir(), nil)
	r := retirementInventory{Inventory{
		Scope: Scope{Project: "project", Session: "chat", Actor: "coordinator"},
		Roots: []Root{{ID: "one", Label: "One", Authority: "v1", Visible: true}},
	}}
	_, err := d.Capture(t.Context(), r, r.Scope)
	testutil.FailErr(t, "capture", err)
	_, err = d.ledger.db.ExecContext(t.Context(), "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<5000) INSERT INTO generations SELECT 'scope '||i,i FROM n")
	testutil.FailErr(t, "fill the ledger", err)
	save := func(checks int64) (int64, error) {
		parent, cancel := context.WithCancel(t.Context())
		defer cancel()
		ctx := interruptedContext{parent, cancel, new(atomic.Int64)}
		ctx.left.Store(checks)
		release, err := d.pin(ctx, true)
		if err == nil {
			release()
		}
		return ctx.left.Load(), err
	}
	const plenty = 1 << 40
	left, err := save(plenty)
	testutil.FailErr(t, "save", err)
	checks := plenty - left
	if checks <= 0 {
		t.Fatal("saving never asks whether it was canceled")
	}
	for round := range 2 {
		for cut := range checks {
			_, canceled := save(cut)
			var attached int
			testutil.FailErr(t, "list databases", d.ledger.db.QueryRowContext(t.Context(), "SELECT count(*) FROM pragma_database_list WHERE name='durable'").Scan(&attached))
			if attached != 0 {
				t.Fatalf("round %d, canceled at check %d of %d (%v): the saved names stay attached", round, cut, checks, canceled)
			}
			if _, err := save(plenty); err != nil {
				t.Fatalf("round %d, canceled at check %d of %d (%v): the next request: %v", round, cut, checks, canceled, err)
			}
		}
	}
	testutil.FailErr(t, "close", d.Close())
}

type failedReleaseConnector struct {
	failure error
}
type failedReleaseConn struct {
	driver.Conn
	failure error
}

func (c failedReleaseConnector) Driver() driver.Driver { return nil }
func (c failedReleaseConnector) Connect(context.Context) (driver.Conn, error) {
	return failedReleaseConn{failure: c.failure}, nil
}
func (c failedReleaseConn) Close() error { return c.failure }

func TestDirectoryRetirementFailureIsSticky(t *testing.T) {
	for _, deferred := range []bool{false, true} {
		failure := errors.New("pool close failed")
		db := sql.OpenDB(failedReleaseConnector{failure: failure})
		testutil.FailErr(t, "open test pool", db.PingContext(t.Context()))
		d := NewDirectory(filepath.Join(t.TempDir(), "unused"), nil)
		d.ledger = &Ledger{db: db}
		if deferred {
			unpin, err := d.pin(t.Context(), false)
			testutil.FailErr(t, "pin", err)
			testutil.FailErr(t, "defer retirement", d.Retire())
			if err := d.Close(); !errors.Is(err, ErrBusy) {
				t.Fatal("removed held ledger", err)
			}
			unpin()
		}
		for _, closePool := range []func() error{d.Retire, d.Close, d.Retire, d.Close} {
			if err := closePool(); !errors.Is(err, failure) {
				t.Fatalf("lost release failure (deferred=%v): %v", deferred, err)
			}
		}
		if _, err := d.pin(t.Context(), false); err == nil || errors.Is(err, ErrUnavailable) {
			t.Fatal("reopened failed store", err)
		}
	}
}
