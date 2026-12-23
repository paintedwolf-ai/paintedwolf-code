// Package repochangetest provides scoped fixtures over real repository-change resources.
package repochangetest

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
)

func Acquire(t testing.TB) {
	t.Helper()
	release := repochange.AcquireWatcherLifetime()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := release(ctx); err != nil {
			t.Errorf("release repository-change fixture: %v", err)
		}
	})
}

// Suite acquires streams before TestMain runs and returns its final cleanup.
func Suite() func() {
	release := repochange.AcquireWatcherLifetime()
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := release(ctx); err != nil {
			panic("release repository-change suite: " + err.Error())
		}
	}
}

func Watch(t testing.TB, root string) {
	t.Helper()
	Acquire(t)
	var directories []repochange.WatchDirectory
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.IsDir() {
			return err
		}
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		directories = append(directories, repochange.WatchDirectory{Path: path, EntryCount: len(entries)})
		return nil
	})
	if err != nil {
		t.Fatalf("enumerate watcher fixture: %v", err)
	}
	repochange.EnsureRoot(t.Context(), root)
	repochange.SeedExistingWatch(t.Context(), root, directories)
	t.Cleanup(func() { repochange.CloseRoot(root) })
	testutil.WaitFor(t, "watcher fixture coverage is complete", func() bool { return repochange.Coverage(root).Complete })
	if coverage := repochange.Coverage(root); !coverage.Complete {
		t.Fatalf("watcher fixture is incomplete: %+v", coverage)
	}
	repochange.SettleRootStatus(t.Context(), root, 5*time.Second)
}

// DisableSentinel forces the watcher to report that it cannot prove delivery.
func DisableSentinel(t testing.TB) {
	t.Helper()
	deny := func(string, string) bool { return false }
	previous := repochange.SentinelDeviceCheckForTest.Swap(&deny)
	t.Cleanup(func() { repochange.SentinelDeviceCheckForTest.Store(previous) })
}

// HoldDeliverySynced blocks observer delivery for root and returns a channel
// that closes once an observer callback has actually entered the blocked gate.
func HoldDeliverySynced(t testing.TB, root string) (entered <-chan struct{}, release func()) {
	t.Helper()
	clean := filepath.Clean(root)
	started := make(chan struct{})
	gate := make(chan struct{})
	var closeOnce, blockOnce sync.Once
	unregister := repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if filepath.Clean(ev.ProjectDir) != clean {
			return
		}
		blockOnce.Do(func() {
			close(started)
			<-gate
		})
	})
	release = func() {
		closeOnce.Do(func() {
			close(gate)
			unregister()
		})
	}
	t.Cleanup(release)
	return started, release
}

// AwaitDeliveryHeld waits for a HoldDeliverySynced observer to enter, failing
// with a diagnostic message and releasing the hold if it does not enter within
// a bounded window.
func AwaitDeliveryHeld(t testing.TB, entered <-chan struct{}, release func()) {
	t.Helper()
	if err := awaitDeliveryHeld(t.Context(), entered, release, 5*time.Second); err != nil {
		t.Fatal(err)
	}
}

func awaitDeliveryHeld(ctx context.Context, entered <-chan struct{}, release func(), timeout time.Duration) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-entered:
		return nil
	case <-timer.C:
		if release != nil {
			release()
		}
		return fmt.Errorf("blocked delivery observer did not enter within %s", timeout)
	case <-ctx.Done():
		if release != nil {
			release()
		}
		return fmt.Errorf("test context ended before blocked delivery observer entered: %w", ctx.Err())
	}
}

// ControlStream gives root's watch, for the rest of the test, a stream that
// carries no platform events and proves order on every platform: changes
// reach observers only through the test's own notifications. Call it before
// the root is watched.
func ControlStream(t testing.TB, root string) {
	t.Helper()
	replaceStream(t, root, controlledRoot{})
}

// LossyStream gives root's watch, for the rest of the test, a stream that
// drops every platform event without reporting it, as macOS can. Call it
// before the root is watched.
func LossyStream(t testing.TB, root string) {
	t.Helper()
	replaceStream(t, root, controlledRoot{lossy: true})
}

func replaceStream(t testing.TB, root string, stream controlledRoot) {
	t.Helper()
	key := fspath.CanonicalPath(root)
	controlledMu.Lock()
	defer controlledMu.Unlock()
	stream.holds = controlledRoots[key].holds + 1
	controlledRoots[key] = stream
	factory := controlledWatcher
	repochange.WatcherFactoryForTest.Store(&factory)
	t.Cleanup(func() {
		controlledMu.Lock()
		defer controlledMu.Unlock()
		held := controlledRoots[key]
		held.holds--
		controlledRoots[key] = held
		if held.holds == 0 {
			delete(controlledRoots, key)
		}
		if len(controlledRoots) == 0 {
			repochange.WatcherFactoryForTest.Store(nil)
		}
	})
}
