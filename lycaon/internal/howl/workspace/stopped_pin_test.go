package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// endsAt is a context that ends when it is asked for the n-th time.
type endsAt struct {
	context.Context
	mu   sync.Mutex
	left int
	done chan struct{}
}

func newEndsAt(ctx context.Context, n int) *endsAt {
	return &endsAt{Context: ctx, left: n, done: make(chan struct{})}
}

func (c *endsAt) ask() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.left == 0 {
		return true
	}
	if c.left--; c.left == 0 {
		close(c.done)
	}
	return c.left == 0
}

func (c *endsAt) Err() error {
	if c.ask() {
		return context.Canceled
	}
	return nil
}

func (c *endsAt) Done() <-chan struct{} { c.ask(); return c.done }

func openChat(t *testing.T, d *Directory) error {
	t.Helper()
	r := retirementInventory{Inventory{
		Scope: Scope{Project: "project", Session: "chat", Actor: "coordinator"},
		Roots: []Root{{ID: "one", Label: "One", Authority: "v1", Visible: true}},
	}}
	_, err := d.Capture(t.Context(), r, r.Scope)
	return err
}

func saveIn(ctx context.Context, d *Directory) error {
	release, err := d.pin(ctx, true)
	if err == nil {
		release()
	}
	return err
}

// A stop can land wherever a save asks its context. A save that fails then says
// that it was stopped. The chat keeps working: nothing stays attached or open,
// and the next save succeeds.
func TestStoppedSaveLeavesTheChatUsable(t *testing.T) {
	for _, first := range []bool{true, false} {
		stopped := true
		for n := 1; stopped; n++ {
			dir := filepath.Join(t.TempDir(), "private")
			d := NewDirectory(dir, func() error { return os.Mkdir(dir, 0o700) })
			testutil.FailErr(t, "capture", openChat(t, d))
			save := func(ctx context.Context) error { return saveIn(ctx, d) }
			if !first {
				testutil.FailErr(t, "earlier save", save(t.Context()))
			}
			ctx := newEndsAt(t.Context(), n)
			// A save may finish although the stop came; it may not be half done.
			if err := save(ctx); err != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("first save %t, stop %d: %v does not say that it was stopped", first, n, err)
			}
			ctx.mu.Lock()
			stopped = ctx.left == 0
			ctx.mu.Unlock()

			var attached int
			testutil.FailErr(t, "list databases", d.ledger.db.QueryRowContext(t.Context(), "SELECT count(*) FROM pragma_database_list WHERE name='durable'").Scan(&attached))
			if attached != 0 {
				t.Errorf("first save %t, stop %d: the file stays attached", first, n)
			}
			if err := save(t.Context()); err != nil {
				t.Errorf("first save %t, stop %d: next save: %v", first, n, err)
			}
			testutil.FailErr(t, "close", d.Close())
		}
	}
}
