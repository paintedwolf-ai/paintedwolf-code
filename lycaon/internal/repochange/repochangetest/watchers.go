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

	"github.com/lycaon/lycaon/internal/descriptors"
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
	testutil.FailErr(t, "start watcher fixture", startWatch(t, root))
	repochange.SettleRootStatus(t.Context(), root, 5*time.Second)
}

// RebindableWatch opens a workspace through an alias. Its replacement has a
// different physical directory and registration, but the same initial epoch.
func RebindableWatch(t testing.TB) (root string, replace func()) {
	t.Helper()
	dir := t.TempDir()
	Watch(t, dir)
	binding := filepath.Join(dir, "current")
	root = filepath.Join(binding, "project")
	bind := func(name string) {
		t.Helper()
		target := filepath.Join(dir, name)
		testutil.FailErr(t, "create project", os.MkdirAll(filepath.Join(target, "project"), 0700))
		testutil.FailErr(t, "bind workspace", os.Symlink(target, binding))
		// Drain directory creation on the parent stream before observing the
		// new workspace. Delayed setup events can otherwise look like edits.
		SettleWatch(t, dir)
		// Opening advances the physical epoch. Initialize both physical targets
		// before that event, independent of concurrent observer lookups.
		if current := repochange.CurrentEpoch(root); current.Value != 1 {
			t.Fatalf("new physical root already used: %+v", current)
		}
		Watch(t, root)
		SettleWatch(t, root)
	}
	bind("first")
	epoch := repochange.CurrentEpoch(root)
	watch := repochange.Coverage(root)
	return root, func() {
		t.Helper()
		repochange.CloseRoot(root)
		testutil.FailErr(t, "detach workspace", os.Remove(binding))
		bind("second")
		after := repochange.Coverage(root)
		if !after.Complete || after.Continuity() == 0 || watch.SameContinuity(after) || !repochange.EpochCurrent(root, epoch) {
			t.Fatalf("replacement did not preserve epoch %v with a different stream: before=%+v after=%+v", epoch, watch, after)
		}
	}
}

func startWatch(t testing.TB, root string) error {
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
		return fmt.Errorf("enumerate watcher fixture: %w", err)
	}
	repochange.EnsureRoot(t.Context(), root)
	repochange.SeedExistingWatch(t.Context(), root, directories)
	t.Cleanup(func() { repochange.CloseRoot(root) })
	// Registration is synchronous. Only a bound, healthy stream can finish opening.
	var coverage repochange.WatchCoverage
	testutil.WaitFor(t, "watcher fixture opening", func() bool {
		coverage = repochange.Coverage(root)
		return coverage.Complete || !coverage.Watching || coverage.Faulted || coverage.Truncated > 0
	})
	if !coverage.Complete {
		capacity := descriptors.Process().Snapshot()
		return fmt.Errorf("watch registration incomplete: %+v (descriptor capacity %d, reserved %d, watch slots %d)",
			coverage, capacity.Capacity, capacity.Reserved, capacity.ByClass[descriptors.Watch])
	}
	return nil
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

// ControlStream replaces kernel events with explicit notifications for this
// root and its .git folder.
// Set the barrier result before starting the watch.
func ControlStream(t testing.TB, root string, barrier repochange.SettleStatus) {
	t.Helper()
	key := fspath.CanonicalPath(root)
	controlledMu.Lock()
	defer controlledMu.Unlock()
	control := controlledRoots[key]
	if control.users > 0 && control.barrier != barrier {
		t.Fatalf("conflicting watcher barriers for %s", root)
	}
	control.users++
	control.barrier = barrier
	controlledRoots[key] = control
	factory := controlledWatcher
	repochange.WatcherFactoryForTest.Store(&factory)
	t.Cleanup(func() {
		controlledMu.Lock()
		defer controlledMu.Unlock()
		control := controlledRoots[key]
		control.users--
		if control.users == 0 {
			delete(controlledRoots, key)
		} else {
			controlledRoots[key] = control
		}
		if len(controlledRoots) == 0 {
			repochange.WatcherFactoryForTest.Store(nil)
		}
	})
}

// StallStream stops a controlled stream from settling, as a busy machine does.
func StallStream(t testing.TB, root string) {
	t.Helper()
	key := fspath.CanonicalPath(root)
	controlledMu.Lock()
	defer controlledMu.Unlock()
	control, ok := controlledRoots[key]
	if !ok {
		t.Fatalf("no controlled stream for %s", root)
	}
	control.stalled = true
	controlledRoots[key] = control
}
