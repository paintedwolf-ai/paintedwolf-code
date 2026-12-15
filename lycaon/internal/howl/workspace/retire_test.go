package workspace

import (
	"context"
	"errors"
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
				if _, err := f.Visible(ctx); !errors.Is(err, ErrUnavailable) {
					t.Fatalf("reused retiring frame: %v", err)
				}
				last()
			}
			if db.PingContext(ctx) == nil {
				t.Fatal("last release retained the SQL pool")
			}
			if _, err := f.Visible(ctx); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("reused retired frame: %v", err)
			}
			if _, err := d.Capture(ctx, r, r.Scope); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("reopened retired directory: %v", err)
			}
			testutil.FailErr(t, "repeat retirement", d.Retire())
		})
	}
}
