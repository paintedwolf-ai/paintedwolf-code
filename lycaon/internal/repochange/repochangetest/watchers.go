// Package repochangetest provides scoped fixtures over real repository-change resources.
package repochangetest

import (
	"context"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

// CountQuietWaits counts timed waits taken through repochange.WaitQuiet until
// test cleanup runs.
func CountQuietWaits(t testing.TB) *atomic.Int64 {
	t.Helper()
	var waits atomic.Int64
	fn := func(ctx context.Context, d time.Duration) bool {
		waits.Add(1)
		timer := time.NewTimer(d)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
			return true
		}
	}
	previous := repochange.QuietWaitForTest.Swap(&fn)
	t.Cleanup(func() { repochange.QuietWaitForTest.Store(previous) })
	return &waits
}

// HoldDelivery blocks observer delivery for root until release is called (or
// test cleanup runs), so tests can exercise fail-closed unsettled behavior.
func HoldDelivery(t testing.TB, root string) (release func()) {
	t.Helper()
	clean := filepath.Clean(root)
	gate := make(chan struct{})
	var closeOnce, blockOnce sync.Once
	unregister := repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if filepath.Clean(ev.ProjectDir) != clean {
			return
		}
		blockOnce.Do(func() { <-gate })
	})
	release = func() {
		closeOnce.Do(func() {
			close(gate)
			unregister()
		})
	}
	t.Cleanup(release)
	return release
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

// SettleWatch requires the platform barrier and observer delivery. The
// harness controls cancellation, including tests without a wall deadline.
func SettleWatch(t testing.TB, root string) {
	t.Helper()
	if status := repochange.SettleRootStatus(t.Context(), root, time.Duration(math.MaxInt64)); status != repochange.SettleQuiet {
		t.Fatalf("settle %q: %v", root, status)
	}
}
