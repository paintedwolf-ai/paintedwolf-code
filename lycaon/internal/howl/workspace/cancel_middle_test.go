package workspace_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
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

		in, err := f.ReviewOperand(e, reviewBudget{}, true)
		testutil.FailErr(t, "write operand", err)
		var out bytes.Buffer
		in.Args = append(in.Args, "CREATE TABLE note(body); INSERT INTO note VALUES('ok');")
		in.OperationID, in.Stdout = "first-write", &out
		in.AdmitWrite = func(context.Context, shell.Write) error { return nil }

		ctx, cancel := newCutContext(t.Context(), checks)
		defer cancel()
		_, _ = shell.Run(ctx, in)
		stopped = ctx.stopped()

		// Reading must always work after a canceled first write.
		readIn, err := f.ReviewOperand(e, reviewBudget{}, false)
		testutil.FailErr(t, "read operand", err)
		var readOut bytes.Buffer
		readIn.Args = append(readIn.Args, "SELECT 1;")
		readIn.OperationID, readIn.Stdout = "read-after-cancel", &readOut
		if _, err := shell.Run(t.Context(), readIn); err != nil {
			t.Fatalf("read after first write canceled at check %d: %v", checks, err)
		}

		// A subsequent write must also succeed.
		retryIn, err := f.ReviewOperand(e, reviewBudget{}, true)
		testutil.FailErr(t, "retry operand", err)
		var retryOut bytes.Buffer
		retryIn.Args = append(retryIn.Args, "CREATE TABLE IF NOT EXISTS note(body); INSERT INTO note VALUES('retry');")
		retryIn.OperationID, retryIn.Stdout = "retry-write", &retryOut
		retryIn.AdmitWrite = func(context.Context, shell.Write) error { return nil }
		if _, err := shell.Run(t.Context(), retryIn); err != nil {
			t.Fatalf("retry write after cancel at check %d: %v", checks, err)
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

// Canceling Apply at any step before a file is published — including after the
// review is recorded as applying — leaves the review open again so Apply can
// be retried and succeed.
func TestCanceledApplyReopensReviewAtEveryStep(t *testing.T) {
	runOnce := func(t *testing.T, checks int64) (stopped bool) {
		t.Helper()
		_, _, d, f, key := reviewFixture(t)
		t.Cleanup(func() { testutil.FailErr(t, "close directory", d.Close()) })
		reviews, err := f.Reviews(key, reviewBudget{}, smallEdit)
		testutil.FailErr(t, "reviews", err)
		intent := renameIntent(t, key, "def-1", "Renamed")
		testutil.FailErr(t, "admit", reviews.Admit(t.Context(), []relation.Intent{intent}))
		if left := reviews.Enqueue(t.Context(), []relation.Intent{intent}); len(left) != 0 {
			t.Fatalf("enqueue left = %v", left)
		}
		testutil.FailErr(t, "prepare", reviews.Prepare(t.Context()))
		items, err := reviews.List(t.Context())
		testutil.FailErr(t, "list ready", err)
		if len(items) != 1 || items[0].State != workspace.ReviewReady {
			t.Fatalf("prepared reviews = %+v", items)
		}
		id, digest := items[0].Intent.PlanID, items[0].Preview.Digest

		publish := func(ctx context.Context, _ relation.Intent, _ relation.Preview, bases []string, record func([]string) error) ([]workspace.FileResult, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			ids := make([]string, len(bases))
			for i := range bases {
				ids[i] = fmt.Sprintf("journal-%d", i)
			}
			if err := record(ids); err != nil {
				return nil, err
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			out := make([]workspace.FileResult, len(bases))
			for i := range bases {
				out[i] = workspace.FileApplied
			}
			return out, nil
		}

		ctx, cancel := newCutContext(t.Context(), checks)
		defer cancel()
		applied, applyErr := reviews.Decide(ctx, id, digest, true, publish)
		stopped = ctx.stopped()

		if applyErr == nil {
			if applied.State != workspace.ReviewApplied {
				t.Fatalf("check %d: applied state = %q want applied", checks, applied.State)
			}
			return stopped
		}
		// Nothing was published, so the review must be open (ready) again.
		after, err := reviews.List(t.Context())
		testutil.FailErr(t, "list after canceled apply", err)
		if len(after) != 1 || after[0].State != workspace.ReviewReady {
			t.Fatalf("check %d (err=%v): state after canceled apply = %+v, want ready", checks, applyErr, after)
		}
		retried, err := reviews.Decide(t.Context(), id, digest, true, publish)
		testutil.FailErr(t, fmt.Sprintf("retry apply after cancel at check %d", checks), err)
		if retried.State != workspace.ReviewApplied {
			t.Fatalf("check %d: retried state = %q want applied", checks, retried.State)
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
		t.Fatal("Apply never checked context cancellation")
	}
}

// Canceling an approved destructive statement at any step where nothing is saved
// leaves the approval valid for the retry.
func TestCanceledApprovedStatementKeepsApprovalAtEveryStep(t *testing.T) {
	runOnce := func(t *testing.T, checks int64) (stopped bool) {
		t.Helper()
		dir := filepath.Join(t.TempDir(), "private")
		d := workspace.NewDirectory(dir, func() error { return os.Mkdir(dir, 0o700) })
		t.Cleanup(func() { testutil.FailErr(t, "close directory", d.Close()) })
		r := roots(root("one", "A"))
		f, err := d.Capture(t.Context(), r, r.Scope)
		testutil.FailErr(t, "capture", err)
		e := f.Entries()[0]

		// Seed a table with rows so DELETE requires approval.
		seed, err := f.ReviewOperand(e, reviewBudget{}, true)
		testutil.FailErr(t, "seed operand", err)
		var seedOut bytes.Buffer
		seed.Args = append(seed.Args, "CREATE TABLE work(i); INSERT INTO work VALUES(1),(2);")
		seed.OperationID, seed.Stdout = "seed", &seedOut
		seed.AdmitWrite = func(context.Context, shell.Write) error { return nil }
		seedRes, err := shell.Run(t.Context(), seed)
		testutil.FailErr(t, "seed run", err)
		gen := seedRes.Commits[len(seedRes.Commits)-1].Generation

		// First destructive attempt registers the pending write challenge.
		delSQL := "DELETE FROM work WHERE i = 1;"
		runDelete := func(ctx context.Context, op string) (shell.Result, error) {
			in, err := f.ReviewOperand(e, reviewBudget{}, true)
			testutil.FailErr(t, "delete operand", err)
			var out bytes.Buffer
			in.Args = append(in.Args, delSQL)
			in.OperationID, in.Stdout = op, &out
			gate := f.WriteGate(e, nil, nil)
			in.AdmitWrite = gate.Admit
			res, runErr := shell.Run(ctx, in)
			gate.Finish(ctx, res, runErr)
			return res, runErr
		}
		if _, err := runDelete(t.Context(), "ask"); err == nil {
			t.Fatal("unapproved destructive write succeeded")
		}
		pending, err := f.PendingWrites(t.Context(), e, gen, nil)
		testutil.FailErr(t, "pending writes", err)
		if len(pending) != 1 {
			t.Fatalf("pending writes = %+v want 1", pending)
		}
		_, err = f.DecideWrite(t.Context(), e, gen, pending[0].ID, pending[0].Digest, true, nil)
		testutil.FailErr(t, "approve write", err)

		// Run the approved statement with cancellation at check `checks`.
		ctx, cancel := newCutContext(t.Context(), checks)
		defer cancel()
		res, runErr := runDelete(ctx, "approved-run")
		stopped = ctx.stopped()

		if len(res.Commits) > 0 || shell.Kind(runErr) == shell.Uncertain {
			// The change was saved (or outcome uncertain); approval is legitimately spent.
			return stopped
		}
		if runErr == nil && !errors.Is(ctx.Err(), context.Canceled) {
			t.Fatalf("check %d: saved nothing without error", checks)
		}
		// Nothing was saved: the approval must still be valid for the retry.
		retryRes, retryErr := runDelete(t.Context(), "retry-approved")
		if retryErr != nil || len(retryRes.Commits) == 0 {
			t.Fatalf("check %d (first err=%v): retry lost approval: res=%+v err=%v", checks, runErr, retryRes, retryErr)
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
		t.Fatal("approved statement never checked context cancellation")
	}
}
