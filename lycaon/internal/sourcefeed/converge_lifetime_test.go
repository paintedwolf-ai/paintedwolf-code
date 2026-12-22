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

func firePending(t *testing.T, c *changeConverger) <-chan struct{} {
	t.Helper()
	c.mu.Lock()
	c.stopTimerLocked()
	generation := c.generation
	c.mu.Unlock()
	done := make(chan struct{})
	go func() { defer close(done); c.fire(t.Context(), generation) }()
	return done
}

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
	t.Cleanup(func() { c.close(t.Context()) })
	t.Cleanup(releaseFirst)
	t.Cleanup(releaseSecond)
	root := RootSpec{ID: "root"}
	c.queue(t.Context(), root, "first")
	requireConvergerBusy(t, c)
	firstDone := firePending(t, c)
	if path := <-entered; path != "first" {
		t.Fatal(path)
	}
	requireConvergerBusy(t, c)
	c.queue(t.Context(), root, "second")
	secondDone := firePending(t, c)
	if path := <-entered; path != "second" {
		t.Fatal(path)
	}
	releaseFirst()
	<-firstDone
	requireConvergerBusy(t, c)
	releaseSecond()
	<-secondDone
	testutil.FailErr(t, "wait for overlapping publications", c.wait(t.Context()))
	c.queue(t.Context(), root, "third")
	requireConvergerBusy(t, c)
	<-firePending(t, c)
	if path := <-entered; path != "third" {
		t.Fatal(path)
	}
	testutil.FailErr(t, "wait for reused converger", c.wait(t.Context()))
}

func TestChangeConvergerCloseJoinsPendingPublication(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	t.Cleanup(finish)
	c := newChangeConverger(time.Hour, time.Hour, func(context.Context, pendingExternalBatch) { close(entered); <-release })
	c.queueResync(t.Context())
	closed := make(chan struct{})
	go func() { defer close(closed); c.close(t.Context()) }()
	<-entered
	requireConvergerBusy(t, c)
	finish()
	<-closed
	testutil.FailErr(t, "wait for close publication", c.wait(t.Context()))
	c.queueResync(t.Context())
	testutil.FailErr(t, "wait after closed admission", c.wait(t.Context()))
}

func TestWatchLifetimeWaitIncludesQueuedBatch(t *testing.T) {
	lifetime := &WatchLifetime{}
	c := newChangeConverger(time.Hour, time.Hour, func(context.Context, pendingExternalBatch) {})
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
	<-firePending(t, c)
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
	c.queueResync(t.Context())
	done := firePending(t, c)
	<-entered
	lifetime.Stop(t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := lifetime.Wait(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("stopping lifetime lost publication = %v", err)
	}
	finish()
	<-done
	testutil.FailErr(t, "drain stopped watch lifetime", lifetime.Wait(t.Context()))
	testutil.FailErr(t, "drain stopped converger", c.wait(t.Context()))
}

type embeddedWatchHost struct {
	watches WatchLifetime
	marker  [64]byte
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

	stopAndWaitWithBlockedFlush := func() (weak.Pointer[embeddedWatchHost], <-chan struct{}) {
		host := &embeddedWatchHost{}
		roots := []RootSpec{{ID: "root", WorkspaceID: "ws", Path: t.TempDir()}}
		EnsureProjectWatch(t.Context(), &host.watches, "removed-converger-drain", "", roots, func(context.Context, string, ExternalBatch) {})
		watchRegMu.Lock()
		w := watchers[watchKey{"removed-converger-drain", ""}]
		c := w.changes
		watchRegMu.Unlock()

		origFlush := c.flush
		c.mu.Lock()
		c.flush = func(ctx context.Context, batch pendingExternalBatch) {
			close(entered)
			<-release
			origFlush(ctx, batch)
		}
		c.mu.Unlock()

		c.queueResync(t.Context())
		done := firePending(t, c)
		<-entered

		host.watches.Stop(t.Context())

		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		if err := host.watches.Wait(canceled); !errors.Is(err, context.Canceled) {
			t.Fatalf("WatchLifetime.Wait returned %v while removed converger flush was still active, want context.Canceled", err)
		}

		finish()
		<-done
		testutil.FailErr(t, "drain stopped watch lifetime", host.watches.Wait(t.Context()))
		return weak.Make(host), done
	}

	weakHost, _ := stopAndWaitWithBlockedFlush()
	runtime.GC()
	if weakHost.Value() != nil {
		t.Fatal("WatchLifetime.Wait returned while enclosing host was still retained")
	}
}

// TestWatchLifetimeWaitJoinsFiredTimerAfterClose proves that a time.AfterFunc
// callback that already fired before changeConverger.close stopped the timer
// is joined by WatchLifetime.Wait before returning, so its stack cannot retain
// the enclosing host across runtime.GC().
func TestWatchLifetimeWaitJoinsFiredTimerAfterClose(t *testing.T) {
	timerEntered, releaseTimer := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseTimer) })
	t.Cleanup(release)

	stopAndWaitWithFiredTimer := func() weak.Pointer[embeddedWatchHost] {
		host := &embeddedWatchHost{}
		roots := []RootSpec{{ID: "root", WorkspaceID: "ws", Path: t.TempDir()}}
		EnsureProjectWatch(t.Context(), &host.watches, "fired-timer-drain", "", roots, func(context.Context, string, ExternalBatch) {})
		watchRegMu.Lock()
		c := watchers[watchKey{"fired-timer-drain", ""}].changes
		watchRegMu.Unlock()

		c.mu.Lock()
		c.quiet = time.Nanosecond
		c.maxDelay = time.Nanosecond
		c.onTimerEnter = func() {
			close(timerEntered)
			<-releaseTimer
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
		testutil.FailErr(t, "drain stopped watch lifetime", host.watches.Wait(t.Context()))
		return weak.Make(host)
	}

	weakHost := stopAndWaitWithFiredTimer()
	runtime.GC()
	if weakHost.Value() != nil {
		t.Fatal("WatchLifetime.Wait returned while enclosing host was still retained by fired timer")
	}
}
