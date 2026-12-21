package repochangetest

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestAwaitDeliveryHeldReturnsWhenEnteredWithoutReleasing(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	close(entered)
	released := false
	release := func() { released = true }

	if err := awaitDeliveryHeld(t.Context(), entered, release, time.Second); err != nil {
		t.Fatalf("awaitDeliveryHeld returned unexpected error: %v", err)
	}
	if released {
		t.Fatal("release was called even though observer entered")
	}
	AwaitDeliveryHeld(t, entered, release)
	if released {
		t.Fatal("AwaitDeliveryHeld called release even though observer entered")
	}
}

func TestAwaitDeliveryHeldTimeoutUnblocksObserverBeforeReturning(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	gate := make(chan struct{})
	observerDone := make(chan struct{})
	go func() {
		<-gate
		close(observerDone)
	}()

	err := awaitDeliveryHeld(t.Context(), entered, func() { close(gate) }, 0)
	if err == nil || !strings.Contains(err.Error(), "did not enter") {
		t.Fatalf("awaitDeliveryHeld timeout error = %v, want did-not-enter error", err)
	}
	testutil.AwaitClosed(t, "release unblocked blocked observer on timeout", observerDone)
}

func TestAwaitDeliveryHeldCanceledContextUnblocksObserverBeforeReturning(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	entered := make(chan struct{})
	gate := make(chan struct{})
	observerDone := make(chan struct{})
	go func() {
		<-gate
		close(observerDone)
	}()

	err := awaitDeliveryHeld(ctx, entered, func() { close(gate) }, time.Hour)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("awaitDeliveryHeld canceled error = %v, want context.Canceled", err)
	}
	testutil.AwaitClosed(t, "release unblocked blocked observer on cancellation", observerDone)
}

func TestSuiteCleanupCancelsBlockedReleaseAtSharedDeadline(t *testing.T) {
	t.Parallel()

	started := time.Unix(1_000, 0)
	wantDeadline := started
	var seenDeadline time.Time
	var hadDeadline bool
	var canceled bool

	cleanup := suiteCleanup(started, func(ctx context.Context) error {
		seenDeadline, hadDeadline = ctx.Deadline()
		<-ctx.Done()
		canceled = errors.Is(ctx.Err(), context.DeadlineExceeded)
		return ctx.Err()
	}, func(time.Time) (time.Time, bool) {
		return wantDeadline, true
	})

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		cleanup()
	}()

	if !hadDeadline || !seenDeadline.Equal(wantDeadline) {
		t.Fatalf("release context deadline = %v (%v), want %v (true)", seenDeadline, hadDeadline, wantDeadline)
	}
	if !canceled {
		t.Fatal("release context was not canceled with context.DeadlineExceeded")
	}
	panicErr, ok := recovered.(error)
	if !ok || !errors.Is(panicErr, context.DeadlineExceeded) {
		t.Fatalf("blocked suite cleanup panic = %T (%v), want error wrapping context.DeadlineExceeded", recovered, recovered)
	}
}

func TestSuiteCleanupCompletesNormallyUnderSharedDeadline(t *testing.T) {
	t.Parallel()

	started := time.Now()
	wantDeadline, wantBounded := testutil.WaitDeadline(t)
	var called bool
	var seenDeadline time.Time
	var hadDeadline bool
	var releaseErr error

	cleanup := suiteCleanup(started, func(ctx context.Context) error {
		called = true
		seenDeadline, hadDeadline = ctx.Deadline()
		releaseErr = ctx.Err()
		return releaseErr
	}, func(time.Time) (time.Time, bool) {
		return wantDeadline, wantBounded
	})

	cleanup()
	if !called {
		t.Fatal("suite cleanup did not call release")
	}
	if releaseErr != nil {
		t.Fatalf("release observed canceled context: %v", releaseErr)
	}
	if hadDeadline != wantBounded {
		t.Fatalf("release context has deadline = %v, want %v", hadDeadline, wantBounded)
	}
	if wantBounded && !seenDeadline.Equal(wantDeadline) {
		t.Fatalf("release context deadline = %v, want %v", seenDeadline, wantDeadline)
	}
}

func TestSuiteCleanupRunsUnboundedWithoutSharedDeadline(t *testing.T) {
	t.Parallel()

	started := time.Unix(1_000, 0)
	var hadDeadline bool
	cleanup := suiteCleanup(started, func(ctx context.Context) error {
		_, hadDeadline = ctx.Deadline()
		return nil
	}, func(time.Time) (time.Time, bool) {
		return time.Time{}, false
	})

	cleanup()
	if hadDeadline {
		t.Fatal("unbounded suite cleanup attached a deadline")
	}

	wantErr := errors.New("shutdown failed")
	failCleanup := suiteCleanup(started, func(context.Context) error {
		return wantErr
	}, func(time.Time) (time.Time, bool) {
		return time.Time{}, false
	})
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		failCleanup()
	}()
	panicErr, ok := recovered.(error)
	if !ok || !errors.Is(panicErr, wantErr) {
		t.Fatalf("unbounded failure panic = %T (%v), want error wrapping %v", recovered, recovered, wantErr)
	}
}

func TestExpectedSettleStatusMatchesBarrierOrdering(t *testing.T) {
	t.Parallel()
	if got := expectedSettleStatus(true); got != repochange.SettleQuiet {
		t.Fatalf("expectedSettleStatus(true) = %v, want SettleQuiet", got)
	}
	if got := expectedSettleStatus(false); got != repochange.SettleUnproven {
		t.Fatalf("expectedSettleStatus(false) = %v, want SettleUnproven", got)
	}
}
