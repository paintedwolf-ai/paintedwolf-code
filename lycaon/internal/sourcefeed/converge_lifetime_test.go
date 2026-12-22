package sourcefeed

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"
	"weak"

	"github.com/lycaon/lycaon/internal/testutil"
)

func requireConvergerBusy(t *testing.T, c *changeConverger) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := c.wait(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("busy converger wait = %v", err)
	}
}

func TestChangeConvergerWaitIncludesQueuedAndOverlappingPublication(t *testing.T) {
	entered := make(chan string, 3)
	first, second := make(chan struct{}), make(chan struct{})
	releaseFirst, releaseSecond := sync.OnceFunc(func() { close(first) }), sync.OnceFunc(func() { close(second) })
	c := newChangeConverger(time.Hour, time.Hour, func(_ context.Context, batch pendingExternalBatch) {
		path := batch.changes[0].rel
		entered <- path
		if path == "first" {
			<-first
		}
		if path == "second" {
			<-second
		}
	})
	scheduled := installManualTimer(c)
	t.Cleanup(func() { c.close(t.Context()) })
	t.Cleanup(releaseFirst)
	t.Cleanup(releaseSecond)
	root := RootSpec{ID: "root"}
	c.queue(t.Context(), root, "first")
	requireConvergerBusy(t, c)
	firstDone := fireScheduled(t, scheduled)
	if path := testutil.Receive(t, "first flush path", entered); path != "first" {
		t.Fatal(path)
	}
	requireConvergerBusy(t, c)
	c.queue(t.Context(), root, "second")
	secondDone := fireScheduled(t, scheduled)
	if path := testutil.Receive(t, "second flush path", entered); path != "second" {
		t.Fatal(path)
	}
	releaseFirst()
	testutil.AwaitClosed(t, "first flush exited", firstDone)
	requireConvergerBusy(t, c)
	releaseSecond()
	testutil.AwaitClosed(t, "second flush exited", secondDone)
	testutil.FailErr(t, "wait for overlapping publications", c.wait(t.Context()))
	c.queue(t.Context(), root, "third")
	requireConvergerBusy(t, c)
	testutil.AwaitClosed(t, "third flush exited", fireScheduled(t, scheduled))
	if path := testutil.Receive(t, "third flush path", entered); path != "third" {
		t.Fatal(path)
	}
	testutil.FailErr(t, "wait for reused converger", c.wait(t.Context()))
}

func TestChangeConvergerCloseJoinsPendingPublication(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	t.Cleanup(finish)
	c := newChangeConverger(time.Hour, time.Hour, func(context.Context, pendingExternalBatch) { close(entered); <-release })
	installManualTimer(c)
	c.queueResync(t.Context())
	closed := make(chan struct{})
	go func() { defer close(closed); c.close(t.Context()) }()
	testutil.AwaitClosed(t, "close publication entered", entered)
	requireConvergerBusy(t, c)
	finish()
	testutil.AwaitClosed(t, "converger closed", closed)
	testutil.FailErr(t, "wait for close publication", c.wait(t.Context()))
	c.queueResync(t.Context())
	testutil.FailErr(t, "wait after closed admission", c.wait(t.Context()))
}

func TestWatchLifetimeWaitIncludesQueuedBatch(t *testing.T) {
	lifetime := &WatchLifetime{}
	c := newChangeConverger(time.Hour, time.Hour, func(context.Context, pendingExternalBatch) {})
	scheduled := installManualTimer(c)
	key := watchKey{"queued-lifetime", ""}
	watchRegMu.Lock()
	watchers[key] = &projectWatch{lifetime: lifetime, changes: c}
	watchRegMu.Unlock()
	t.Cleanup(func() { watchRegMu.Lock(); delete(watchers, key); watchRegMu.Unlock(); c.close(t.Context()) })
	c.queueResync(t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := lifetime.Wait(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("queued lifetime wait = %v", err)
	}
	testutil.AwaitClosed(t, "queued batch flushed", fireScheduled(t, scheduled))
	testutil.FailErr(t, "drain queued watch lifetime", lifetime.Wait(t.Context()))
}

func TestWatchLifetimeStopJoinsConvergerPublication(t *testing.T) {
	lifetime := &WatchLifetime{}
	entered, release := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	t.Cleanup(func() { lifetime.Stop(t.Context()); _ = lifetime.Wait(t.Context()) })
	t.Cleanup(finish)
	roots := []RootSpec{{ID: "root", WorkspaceID: "ws", Path: t.TempDir()}}
	EnsureProjectWatch(t.Context(), lifetime, "queued-stop", "", roots, func(ctx context.Context, _ string, _ ExternalBatch) { close(entered); <-release })
	watchRegMu.Lock()
	c := watchers[watchKey{"queued-stop", ""}].changes
	watchRegMu.Unlock()
	scheduled := installManualTimer(c)
	c.queueResync(t.Context())
	done := fireScheduled(t, scheduled)
	testutil.AwaitClosed(t, "stopped watch callback entered", entered)
	lifetime.Stop(t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := lifetime.Wait(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("stopping lifetime lost publication = %v", err)
	}
	finish()
	testutil.AwaitClosed(t, "stopped watch flush exited", done)
	testutil.FailErr(t, "drain stopped watch lifetime", lifetime.Wait(t.Context()))
	testutil.FailErr(t, "drain stopped converger", c.wait(t.Context()))
}

type embeddedWatchHost struct {
	projectID string
	watches   WatchLifetime
}

type manualConvergerTimer struct {
	mu      sync.Mutex
	fired   bool
	stopped bool
}

func (m *manualConvergerTimer) Stop() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fired || m.stopped {
		return false
	}
	m.stopped = true
	return true
}

func (m *manualConvergerTimer) markFired() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped || m.fired {
		return false
	}
	m.fired = true
	return true
}

type scheduledConvergerTimer struct {
	timer *manualConvergerTimer
	fn    func()
}

func installManualTimer(c *changeConverger) <-chan scheduledConvergerTimer {
	scheduled := make(chan scheduledConvergerTimer, 1)
	c.mu.Lock()
	c.afterFunc = func(_ time.Duration, fn func()) convergerTimer {
		mt := &manualConvergerTimer{}
		scheduled <- scheduledConvergerTimer{timer: mt, fn: fn}
		return mt
	}
	c.mu.Unlock()
	return scheduled
}

func fireScheduled(t *testing.T, scheduled <-chan scheduledConvergerTimer) <-chan struct{} {
	t.Helper()
	s := testutil.Receive(t, "scheduled converger timer", scheduled)
	if !s.timer.markFired() {
		t.Fatal("scheduled converger timer was already stopped or fired")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.fn()
	}()
	return done
}

// TestWatchLifetimeWaitJoinsRemovedConvergerBeforeHostRelease proves that
// WatchLifetime.Wait joins an in-flight converger publication on a watch that
// Stop already removed from the registry, even before flush enters lifetime.work.
// Without draining removed convergers, the interior pointer &host.watches on
// the active flush goroutine retains the enclosing host across runtime.GC().
func TestWatchLifetimeWaitJoinsRemovedConvergerBeforeHostRelease(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	t.Cleanup(finish)

	stopAndWaitWithBlockedFlush := func() weak.Pointer[embeddedWatchHost] {
		host := &embeddedWatchHost{projectID: "removed-converger-drain"}
		roots := []RootSpec{{ID: "root", WorkspaceID: "ws", Path: t.TempDir()}}
		EnsureProjectWatch(t.Context(), &host.watches, host.projectID, "", roots, func(context.Context, string, ExternalBatch) {})
		watchRegMu.Lock()
		c := watchers[watchKey{host.projectID, ""}].changes
		watchRegMu.Unlock()

		scheduled := installManualTimer(c)
		origFlush := c.flush
		c.mu.Lock()
		c.flush = func(ctx context.Context, batch pendingExternalBatch) {
			close(entered)
			<-release
			origFlush(ctx, batch)
		}
		c.mu.Unlock()

		c.queueResync(t.Context())
		done := fireScheduled(t, scheduled)
		testutil.AwaitClosed(t, "converger flush entered", entered)

		host.watches.Stop(t.Context())

		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		if err := host.watches.Wait(canceled); !errors.Is(err, context.Canceled) {
			t.Fatalf("WatchLifetime.Wait returned %v while removed converger flush was still active, want context.Canceled", err)
		}

		finish()
		testutil.AwaitClosed(t, "converger flush exited", done)
		testutil.FailErr(t, "drain stopped watch lifetime", host.watches.Wait(t.Context()))
		return weak.Make(host)
	}

	weakHost := stopAndWaitWithBlockedFlush()
	runtime.GC()
	if weakHost.Value() != nil {
		t.Fatal("WatchLifetime.Wait returned while enclosing host was still retained")
	}
}

// TestWatchLifetimeWaitJoinsFiredTimerAfterClose proves that a timer callback
// that already fired before changeConverger.close stopped the timer is joined
// by WatchLifetime.Wait before returning, so its stack cannot retain the
// enclosing host across runtime.GC().
func TestWatchLifetimeWaitJoinsFiredTimerAfterClose(t *testing.T) {
	timerEntered, releaseTimer, timerDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseTimer) })
	t.Cleanup(release)

	stopAndWaitWithFiredTimer := func() weak.Pointer[embeddedWatchHost] {
		host := &embeddedWatchHost{projectID: "fired-timer-drain"}
		roots := []RootSpec{{ID: "root", WorkspaceID: "ws", Path: t.TempDir()}}
		EnsureProjectWatch(t.Context(), &host.watches, host.projectID, "", roots, func(context.Context, string, ExternalBatch) {})
		watchRegMu.Lock()
		c := watchers[watchKey{host.projectID, ""}].changes
		watchRegMu.Unlock()

		c.mu.Lock()
		c.afterFunc = func(_ time.Duration, fn func()) convergerTimer {
			go func() {
				defer close(timerDone)
				close(timerEntered)
				<-releaseTimer
				fn()
			}()
			return &manualConvergerTimer{fired: true}
		}
		c.mu.Unlock()

		c.queueResync(t.Context())
		testutil.AwaitClosed(t, "converger timer entered", timerEntered)

		// Stop closes the converger while the fired timer goroutine is still
		// blocked before acquiring c.mu in fire.
		host.watches.Stop(t.Context())

		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		if err := host.watches.Wait(canceled); !errors.Is(err, context.Canceled) {
			t.Fatalf("WatchLifetime.Wait returned %v while fired timer goroutine was still active, want context.Canceled", err)
		}

		release()
		testutil.AwaitClosed(t, "converger timer exited", timerDone)
		testutil.FailErr(t, "drain stopped watch lifetime", host.watches.Wait(t.Context()))
		return weak.Make(host)
	}

	weakHost := stopAndWaitWithFiredTimer()
	runtime.GC()
	if weakHost.Value() != nil {
		t.Fatal("WatchLifetime.Wait returned while enclosing host was still retained by fired timer")
	}
}

// TestWatchLifetimeConcurrentStopAndWaitDrainsRemovedWatch proves that when
// Stop removes a watch and appends it to draining after a concurrent Wait has
// already snapshotted the registry, Wait preserves and drains that watch before
// releasing it or returning.
func TestWatchLifetimeConcurrentStopAndWaitDrainsRemovedWatch(t *testing.T) {
	firstSnapshotted, resumeFirst := make(chan struct{}), make(chan struct{})
	secondSnapshotted := make(chan struct{})
	flushEntered, flushRelease := make(chan struct{}), make(chan struct{})
	unblockFirst := sync.OnceFunc(func() { close(resumeFirst) })
	finishFlush := sync.OnceFunc(func() { close(flushRelease) })
	t.Cleanup(unblockFirst)
	t.Cleanup(finishFlush)

	runInterleaved := func() weak.Pointer[embeddedWatchHost] {
		host := &embeddedWatchHost{projectID: "concurrent-stop-wait"}
		var snapshotCalls sync.Mutex
		calls := 0
		host.watches.mu.Lock()
		host.watches.afterSnapshot = func() {
			snapshotCalls.Lock()
			calls++
			n := calls
			snapshotCalls.Unlock()
			switch n {
			case 1:
				close(firstSnapshotted)
				<-resumeFirst
			case 2:
				close(secondSnapshotted)
			}
		}
		host.watches.mu.Unlock()

		waitErr := make(chan error, 1)
		go func() {
			waitErr <- host.watches.Wait(t.Context())
		}()
		testutil.AwaitClosed(t, "wait took initial snapshot", firstSnapshotted)

		roots := []RootSpec{{ID: "root", WorkspaceID: "ws", Path: t.TempDir()}}
		EnsureProjectWatch(t.Context(), &host.watches, host.projectID, "", roots, func(context.Context, string, ExternalBatch) {})
		watchRegMu.Lock()
		c := watchers[watchKey{host.projectID, ""}].changes
		watchRegMu.Unlock()

		scheduled := installManualTimer(c)
		origFlush := c.flush
		c.mu.Lock()
		c.flush = func(ctx context.Context, batch pendingExternalBatch) {
			close(flushEntered)
			<-flushRelease
			origFlush(ctx, batch)
		}
		c.mu.Unlock()

		c.queueResync(t.Context())
		flushDone := fireScheduled(t, scheduled)
		testutil.AwaitClosed(t, "concurrent flush entered", flushEntered)

		host.watches.Stop(t.Context())
		unblockFirst()
		testutil.AwaitClosed(t, "wait re-snapshotted draining watch", secondSnapshotted)

		if !host.watches.Busy() {
			t.Fatal("WatchLifetime.Busy() = false while concurrent draining flush is active")
		}
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		if err := host.watches.Wait(canceled); !errors.Is(err, context.Canceled) {
			t.Fatalf("WatchLifetime.Wait returned %v while concurrent draining flush was active, want context.Canceled", err)
		}

		finishFlush()
		testutil.AwaitClosed(t, "concurrent flush exited", flushDone)
		testutil.FailErr(t, "concurrent WatchLifetime.Wait", testutil.Receive(t, "concurrent wait result", waitErr))
		return weak.Make(host)
	}

	weakHost := runInterleaved()
	runtime.GC()
	if weakHost.Value() != nil {
		t.Fatal("WatchLifetime.Wait returned while enclosing host was still retained after concurrent Stop")
	}
}

// TestWatchLifetimeWaitJoinsInFlightStopClose proves that Wait and Busy observe
// an in-flight Stop closing a removed watch's converger, so Wait does not
// attempt release before close finishes.
func TestWatchLifetimeWaitJoinsInFlightStopClose(t *testing.T) {
	closeEntered, closeRelease := make(chan struct{}), make(chan struct{})
	finishClose := sync.OnceFunc(func() { close(closeRelease) })
	t.Cleanup(finishClose)

	runDuringStopClose := func() weak.Pointer[embeddedWatchHost] {
		host := &embeddedWatchHost{projectID: "inflight-stop-close"}
		roots := []RootSpec{{ID: "root", WorkspaceID: "ws", Path: t.TempDir()}}
		EnsureProjectWatch(t.Context(), &host.watches, host.projectID, "", roots, func(context.Context, string, ExternalBatch) {})
		watchRegMu.Lock()
		c := watchers[watchKey{host.projectID, ""}].changes
		watchRegMu.Unlock()

		installManualTimer(c)
		origFlush := c.flush
		c.mu.Lock()
		c.flush = func(ctx context.Context, batch pendingExternalBatch) {
			close(closeEntered)
			<-closeRelease
			origFlush(ctx, batch)
		}
		c.mu.Unlock()

		c.queueResync(t.Context())
		stopDone := make(chan struct{})
		go func() {
			defer close(stopDone)
			host.watches.Stop(t.Context())
		}()
		testutil.AwaitClosed(t, "stop close flush entered", closeEntered)

		if !host.watches.Busy() {
			t.Fatal("WatchLifetime.Busy() = false while Stop is closing converger")
		}
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		if err := host.watches.Wait(canceled); !errors.Is(err, context.Canceled) {
			t.Fatalf("WatchLifetime.Wait returned %v while Stop was closing converger, want context.Canceled", err)
		}

		waitErr := make(chan error, 1)
		go func() {
			waitErr <- host.watches.Wait(t.Context())
		}()

		finishClose()
		testutil.AwaitClosed(t, "stop exited", stopDone)
		testutil.FailErr(t, "wait after in-flight stop close", testutil.Receive(t, "wait after stop close", waitErr))
		return weak.Make(host)
	}

	weakHost := runDuringStopClose()
	runtime.GC()
	if weakHost.Value() != nil {
		t.Fatal("WatchLifetime.Wait returned while enclosing host was still retained during Stop close")
	}
}
