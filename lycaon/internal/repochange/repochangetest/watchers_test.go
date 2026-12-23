package repochangetest

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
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

	var releasedBeforeReturn bool
	err := awaitDeliveryHeld(t.Context(), entered, func() {
		releasedBeforeReturn = true
		close(gate)
	}, 0)
	if !errors.Is(err, ErrDeliveryHoldTimeout) || errors.Is(err, context.Canceled) {
		t.Fatalf("awaitDeliveryHeld timeout error = %v, want ErrDeliveryHoldTimeout", err)
	}
	if !releasedBeforeReturn {
		t.Fatal("awaitDeliveryHeld returned before invoking release")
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

func TestSettleWatchDrainsHealthySetupAndRejectsInterruptedOrIncompleteStreams(t *testing.T) {
	root := t.TempDir()
	Watch(t, root)

	var mu sync.Mutex
	var delivered []string
	unregister := repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if filepath.Clean(ev.ProjectDir) != filepath.Clean(root) {
			return
		}
		mu.Lock()
		for _, change := range ev.Changes {
			delivered = append(delivered, change.Path)
		}
		mu.Unlock()
	})
	t.Cleanup(unregister)

	repochange.NotifyWorktreeChangesDebounced(t.Context(), root, []repochange.WorktreeChange{{Path: "setup.go", Kind: repochange.WorktreeChangeContent}}, repochange.SourceMutation)
	SettleWatch(t, root)
	mu.Lock()
	gotDelivered := append([]string(nil), delivered...)
	mu.Unlock()
	if len(gotDelivered) != 1 || gotDelivered[0] != "setup.go" {
		t.Fatalf("SettleWatch did not drain observer delivery: delivered=%v", gotDelivered)
	}

	healthyCov := repochange.WatchCoverage{Watching: true, Complete: true}
	if err := checkSettleWatch(repochange.SettleUnproven, false, healthyCov); err != nil {
		t.Fatalf("healthy unordered settle rejected: %v", err)
	}
	if err := checkSettleWatch(repochange.SettleUnproven, true, healthyCov); err == nil {
		t.Fatal("ordered platform accepted SettleUnproven")
	}
	if err := checkSettleWatch(repochange.SettleInterrupted, false, healthyCov); err == nil {
		t.Fatal("interrupted unordered stream accepted as healthy setup")
	}
	if err := checkSettleWatch(repochange.SettleUnproven, false, repochange.WatchCoverage{Watching: true, Complete: true, Faulted: true}); err == nil {
		t.Fatal("faulted watcher coverage accepted as healthy setup")
	}
	if err := checkSettleWatch(repochange.SettleUnproven, false, repochange.WatchCoverage{Watching: true, Complete: false}); err == nil {
		t.Fatal("incomplete watcher coverage accepted as healthy setup")
	}
	if err := checkSettleWatch(repochange.SettleUnsettled, false, healthyCov); err == nil {
		t.Fatal("unsettled watcher accepted as healthy setup")
	}
}

func TestControlledStreamsIsolateDeliveryAndBarrierByRoot(t *testing.T) {
	quiet, delayed := t.TempDir(), t.TempDir()
	ControlStream(t, quiet, repochange.SettleQuiet)
	ControlStream(t, delayed, repochange.SettleUnproven)
	Watch(t, quiet)
	Watch(t, delayed)

	quietEpoch, delayedEpoch := repochange.CurrentEpoch(quiet), repochange.CurrentEpoch(delayed)
	Touch(t, delayed)
	for root, want := range map[string]repochange.SettleStatus{
		quiet:   repochange.SettleQuiet,
		delayed: repochange.SettleUnproven,
	} {
		if got := repochange.SettleRootStatus(t.Context(), root, 5*time.Second); got != want {
			t.Errorf("barrier for %s = %v, want %v", root, got, want)
		}
	}
	if !repochange.EpochCurrent(quiet, quietEpoch) || repochange.EpochCurrent(delayed, delayedEpoch) {
		t.Fatal("only the notified root should advance its epoch")
	}
}
