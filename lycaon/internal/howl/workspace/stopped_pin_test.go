package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/testutil"
)

// endsAt is a context that ends when the save asks it for the n-th time. The
// answer waits until everyone who watches the context has acted on its end, so
// a statement that already took effect still learns that it was stopped.
type endsAt struct {
	context.Context
	left int
	done chan struct{}
}

func newEndsAt(ctx context.Context, n int) *endsAt {
	return &endsAt{Context: ctx, left: n, done: make(chan struct{})}
}

func (c *endsAt) ask() {
	if !insideSave() || c.left == 0 {
		return
	}
	if c.left--; c.left == 0 {
		close(c.done)
		synctest.Wait()
	}
}

// insideSave tells the save's own questions from those of the goroutines that
// the driver starts to watch the context.
func insideSave() bool {
	callers := make([]uintptr, 64)
	frames := runtime.CallersFrames(callers[:runtime.Callers(1, callers)])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, ".saveIn") {
			return true
		}
		if !more {
			return false
		}
	}
}

func (c *endsAt) Err() error {
	c.ask()
	select {
	case <-c.done:
		return context.Canceled
	default:
		return nil
	}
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
	synctest.Test(t, stopSaveEverywhere)
}

func stopSaveEverywhere(t *testing.T) {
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
			stopped = ctx.left == 0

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
