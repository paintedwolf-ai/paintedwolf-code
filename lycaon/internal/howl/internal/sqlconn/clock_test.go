package sqlconn

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"modernc.org/sqlite"
)

type fakeTimer struct {
	clk      *fakeClock
	deadline time.Time
	fn       func()
	stopped  bool
	fired    bool
}

func (t *fakeTimer) Stop() bool {
	t.clk.mu.Lock()
	defer t.clk.mu.Unlock()
	if t.stopped || t.fired {
		return false
	}
	t.stopped = true
	return true
}

type fakeClock struct {
	mu     sync.Mutex
	cur    time.Time
	timers []*fakeTimer
}

func newFakeClock() *fakeClock {
	return &fakeClock{cur: time.Date(2026, 4, 3, 0, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cur
}

func (c *fakeClock) afterFunc(d time.Duration, f func()) clockTimer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{clk: c, deadline: c.cur.Add(d), fn: f}
	c.timers = append(c.timers, t)
	return t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.cur = c.cur.Add(d)
	var due []*fakeTimer
	for _, t := range c.timers {
		if !t.stopped && !t.fired && !t.deadline.After(c.cur) {
			t.fired = true
			due = append(due, t)
		}
	}
	c.mu.Unlock()
	for _, t := range due {
		t.fn()
	}
}

func TestStatementClockPreparationLongerThanLimitDoesNotEndStatement(t *testing.T) {
	db, c, err := Open(t.Context(), sqlite.NewPrivateDriver(), ":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(); _ = db.Close() })

	clk := newFakeClock()
	err = meterWithClock(t.Context(), c, MaxTicks, 15*time.Second, clk, func(ctx context.Context) error {
		clk.advance(5 * time.Second) // 5s own work
		if err := relation.RunPreparation(ctx, func(prepCtx context.Context) error {
			clk.advance(45 * time.Second) // 45s shared preparation (> 15s limit)
			return prepCtx.Err()
		}); err != nil {
			return err
		}
		clk.advance(5 * time.Second) // 5s more own work (10s total own < 15s)
		var one int
		return c.QueryRowContext(ctx, "SELECT 1").Scan(&one)
	})
	if err != nil {
		t.Fatalf("statement failed after long preparation: %v", err)
	}
}

func TestStatementClockOwnWorkLongerThanLimitEndsStatement(t *testing.T) {
	db, c, err := Open(t.Context(), sqlite.NewPrivateDriver(), ":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(); _ = db.Close() })

	clk := newFakeClock()
	err = meterWithClock(t.Context(), c, MaxTicks, 15*time.Second, clk, func(ctx context.Context) error {
		if ctx.Err() != nil {
			t.Fatalf("ctx.Err() before expiry = %v, want nil", ctx.Err())
		}
		childCancelCtx, childCancel := context.WithCancel(ctx)
		defer childCancel()
		type clockTestKey struct{}
		childValueCtx := context.WithValue(ctx, clockTestKey{}, "v")
		childTimeoutCtx, childTimeoutCancel := context.WithTimeout(ctx, time.Hour)
		defer childTimeoutCancel()

		clk.advance(16 * time.Second)
		for name, c := range map[string]context.Context{
			"statement":   ctx,
			"WithCancel":  childCancelCtx,
			"WithValue":   childValueCtx,
			"WithTimeout": childTimeoutCtx,
		} {
			var causeLim *hardening.Limit
			if cause := context.Cause(c); !errors.As(cause, &causeLim) || causeLim.Time != 15*time.Second {
				t.Fatalf("%s context.Cause() = %v, want hardening.Limit{Time: 15s}", name, cause)
			}
		}
		return ctx.Err()
	})
	var lim *hardening.Limit
	if !errors.As(err, &lim) || lim.Time != 15*time.Second {
		t.Fatalf("own-work timeout err = %v, want hardening.Limit{Time: 15s}", err)
	}
}

func TestStatementClockReportsWhicheverEndedTheStatementFirst(t *testing.T) {
	db, c, err := Open(t.Context(), sqlite.NewPrivateDriver(), ":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(); _ = db.Close() })

	for _, limitFirst := range []bool{true, false} {
		clk := newFakeClock()
		parent, cancel := context.WithCancel(t.Context())
		err := meterWithClock(parent, c, MaxTicks, 15*time.Second, clk, func(ctx context.Context) error {
			if limitFirst {
				clk.advance(16 * time.Second)
				cancel()
			} else {
				cancel()
				clk.advance(16 * time.Second)
			}
			return ctx.Err()
		})
		cancel()
		var lim *hardening.Limit
		if got := errors.As(err, &lim); got != limitFirst {
			t.Fatalf("limit first = %v: err = %v, reported limit = %v", limitFirst, err, got)
		}
		if got := errors.Is(err, context.Canceled); got == limitFirst {
			t.Fatalf("limit first = %v: err = %v, reported cancel = %v", limitFirst, err, got)
		}
	}
}

func TestStatementClockCallerErrorsPropagateToDerivedContexts(t *testing.T) {
	t.Run("caller cancel synchronous in derived context", func(t *testing.T) {
		clk := newFakeClock()
		parent, cancel := context.WithCancel(t.Context())
		limited, sc := newStatementClock(parent, 15*time.Second, clk)
		defer sc.stop()

		child, childCancel := context.WithCancel(limited)
		defer childCancel()
		if limited.Err() != nil || child.Err() != nil {
			t.Fatalf("Err() before cancel = (%v, %v), want (nil, nil)", limited.Err(), child.Err())
		}

		cancel()
		// Parent cancellation must propagate synchronously to derived contexts
		// within cancel(), without waiting for a goroutine.
		select {
		case <-child.Done():
		default:
			t.Fatal("derived child Done() was not closed synchronously by parent cancel")
		}
		if !errors.Is(limited.Err(), context.Canceled) || !errors.Is(child.Err(), context.Canceled) {
			t.Fatalf("synchronous Err() after cancel = (%v, %v), want context.Canceled", limited.Err(), child.Err())
		}
		if sc.timedOut() {
			t.Fatal("caller cancel marked statementClock timedOut")
		}
	})

	t.Run("caller deadline", func(t *testing.T) {
		clk := newFakeClock()
		parent, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()
		limited, sc := newStatementClock(parent, 15*time.Second, clk)
		defer sc.stop()

		child, childCancel := context.WithCancel(limited)
		defer childCancel()
		select {
		case <-child.Done():
		default:
			t.Fatal("derived child Done() was not closed synchronously for expired parent")
		}
		if !errors.Is(limited.Err(), context.DeadlineExceeded) || !errors.Is(child.Err(), context.DeadlineExceeded) {
			t.Fatalf("caller deadline Err() = (%v, %v), want context.DeadlineExceeded", limited.Err(), child.Err())
		}
		if sc.timedOut() {
			t.Fatal("caller deadline marked statementClock timedOut")
		}
	})
}

func TestStatementClockCallerCancelDuringPreparationEndsAtOnce(t *testing.T) {
	db, c, err := Open(t.Context(), sqlite.NewPrivateDriver(), ":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(); _ = db.Close() })

	clk := newFakeClock()
	parent, cancel := context.WithCancel(t.Context())
	defer cancel()

	err = meterWithClock(parent, c, MaxTicks, 15*time.Second, clk, func(ctx context.Context) error {
		return relation.RunPreparation(ctx, func(prepCtx context.Context) error {
			clk.advance(30 * time.Second) // still alive while paused
			if prepCtx.Err() != nil {
				t.Fatalf("preparation canceled before caller cancel: %v", prepCtx.Err())
			}
			cancel()
			<-prepCtx.Done()
			return prepCtx.Err()
		})
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("caller cancel during preparation err = %v, want context.Canceled", err)
	}
	var lim *hardening.Limit
	if errors.As(err, &lim) {
		t.Fatalf("caller cancel during preparation wrongly reported limit: %v", err)
	}
}

func TestStatementClockOwnTimeBeforeAndAfterPreparationAddsUp(t *testing.T) {
	db, c, err := Open(t.Context(), sqlite.NewPrivateDriver(), ":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(); _ = db.Close() })

	clk := newFakeClock()
	err = meterWithClock(t.Context(), c, MaxTicks, 15*time.Second, clk, func(ctx context.Context) error {
		clk.advance(10 * time.Second) // 10s own work before preparation
		if err := relation.RunPreparation(ctx, func(prepCtx context.Context) error {
			clk.advance(60 * time.Second) // 60s preparation does not count
			return prepCtx.Err()
		}); err != nil {
			return err
		}
		clk.advance(4 * time.Second) // 14s total own work: still alive
		if ctx.Err() != nil {
			t.Fatalf("statement expired early at 14s own work: %v", ctx.Err())
		}
		clk.advance(2 * time.Second) // 16s total own work: must expire now
		return ctx.Err()
	})
	var lim *hardening.Limit
	if !errors.As(err, &lim) || lim.Time != 15*time.Second {
		t.Fatalf("accumulated own-work err = %v, want hardening.Limit{Time: 15s}", err)
	}
}

func TestStatementClockPreparationHasOwnLimit(t *testing.T) {
	db, c, err := Open(t.Context(), sqlite.NewPrivateDriver(), ":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(); _ = db.Close() })

	clk := newFakeClock()
	err = meterWithClock(t.Context(), c, MaxTicks, 15*time.Second, clk, func(ctx context.Context) error {
		return relation.RunPreparation(ctx, func(prepCtx context.Context) error {
			clk.advance(10 * time.Minute)
			return prepCtx.Err()
		})
	})
	var lim *hardening.Limit
	if !errors.As(err, &lim) || lim.Time <= 0 {
		t.Fatalf("endless preparation err = %v, want hardening.Limit with positive Time", err)
	}
}

func TestStatementClockRunPreparationAfterStopReturnsError(t *testing.T) {
	clk := newFakeClock()
	limited, sc := newStatementClock(t.Context(), 15*time.Second, clk)
	defer sc.stop()

	sc.mu.Lock()
	sc.stopped = true
	sc.mu.Unlock()

	ran := false
	err := sc.runPreparation(limited, func(context.Context) error {
		ran = true
		return nil
	})
	if ran {
		t.Fatal("runPreparation executed callback after stop")
	}
	if err == nil {
		t.Fatal("runPreparation after stop returned nil, want non-nil error")
	}
}
