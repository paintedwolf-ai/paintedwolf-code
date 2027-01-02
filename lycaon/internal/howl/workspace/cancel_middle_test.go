package workspace_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/testutil"
)

// cutContext cancels itself once its remaining budget of Err/Done checks reaches zero.
type cutContext struct {
	context.Context
	cancel context.CancelFunc
	left   *atomic.Int64
}

func newCutContext(parent context.Context, checks int64) (cutContext, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	c := cutContext{Context: ctx, cancel: cancel, left: new(atomic.Int64)}
	c.left.Store(checks)
	return c, cancel
}

func (c cutContext) tick() {
	if c.left.Add(-1) <= 0 {
		c.cancel()
	}
}

func (c cutContext) Err() error {
	c.tick()
	return c.Context.Err()
}

func (c cutContext) Done() <-chan struct{} {
	c.tick()
	return c.Context.Done()
}

func (c cutContext) stopped() bool { return c.left.Load() <= 0 }

// Canceling the first write to a database at any step — including after its
// activation row is saved and before it is marked ready — leaves reading
// working and lets a later write finish.
func TestCanceledFirstWriteLeavesDatabaseReadableAtEveryStep(t *testing.T) {
	runOnce := func(t *testing.T, checks int64) (stopped bool) {
		t.Helper()
		dir := filepath.Join(t.TempDir(), "private")
		d := workspace.NewDirectory(dir, func() error { return os.Mkdir(dir, 0o700) })
		t.Cleanup(func() { testutil.FailErr(t, "close directory", d.Close()) })
		r := roots(root("one", "A"))
		f, err := d.Capture(t.Context(), r, r.Scope)
		testutil.FailErr(t, "capture", err)
		e := f.Entries()[0]

		in, err := operand(t, f, e, new(testBudget), true)
		testutil.FailErr(t, "write operand", err)
		var out bytes.Buffer
		in.Args = append(in.Args, "CREATE TABLE note(body); INSERT INTO note VALUES('ok');")
		in.OperationID, in.Stdout = "first-write", &out

		ctx, cancel := newCutContext(t.Context(), checks)
		defer cancel()
		_, firstErr := shell.Run(ctx, in)
		stopped = ctx.stopped()

		// Reading must always work after a canceled first write, and if the
		// first write was confirmed (firstErr == nil), its row must be present.
		readIn, err := operand(t, f, e, new(testBudget), false)
		testutil.FailErr(t, "read operand", err)
		var readOut bytes.Buffer
		if firstErr == nil {
			readIn.Args = append(readIn.Args, "SELECT body FROM note;")
		} else {
			readIn.Args = append(readIn.Args, "SELECT 1;")
		}
		readIn.OperationID, readIn.Stdout = "read-after-cancel", &readOut
		if _, err := shell.Run(t.Context(), readIn); err != nil {
			t.Fatalf("read after first write canceled at check %d: %v", checks, err)
		}
		if firstErr == nil && strings.TrimSpace(readOut.String()) != "ok" {
			t.Fatalf("confirmed first write lost at check %d: read=%q", checks, readOut.String())
		}

		// A subsequent write must also succeed without dropping a confirmed note.
		retryIn, err := operand(t, f, e, new(testBudget), true)
		testutil.FailErr(t, "retry operand", err)
		var retryOut bytes.Buffer
		if firstErr == nil {
			retryIn.Args = append(retryIn.Args, "INSERT INTO note VALUES('retry'); SELECT count(*) FROM note WHERE body='ok';")
		} else {
			retryIn.Args = append(retryIn.Args, "CREATE TABLE IF NOT EXISTS note(body); INSERT INTO note VALUES('retry');")
		}
		retryIn.OperationID, retryIn.Stdout = "retry-write", &retryOut

		if _, err := shell.Run(t.Context(), retryIn); err != nil {
			t.Fatalf("retry write after cancel at check %d: %v", checks, err)
		}
		if firstErr == nil && strings.TrimSpace(retryOut.String()) != "1" {
			t.Fatalf("confirmed first write missing after retry at check %d: out=%q", checks, retryOut.String())
		}
		return stopped
	}

	const maxSteps = 2000
	steps := 0
	for cut := int64(1); cut <= maxSteps; cut++ {
		if !runOnce(t, cut) {
			break
		}
		steps++
	}
	if steps == 0 {
		t.Fatal("first write never checked context cancellation")
	}
}
