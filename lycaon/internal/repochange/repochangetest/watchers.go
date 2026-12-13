// Package repochangetest provides scoped fixtures over real repository-change resources.
package repochangetest

import (
	"context"
	"io/fs"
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
	_, release = HoldDeliverySynced(t, root)
	return release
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
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-entered:
	case <-timer.C:
		if release != nil {
			release()
		}
		t.Fatal("blocked delivery observer did not enter within 5s")
	case <-t.Context().Done():
		if release != nil {
			release()
		}
		t.Fatalf("test context ended before blocked delivery observer entered: %v", t.Context().Err())
	}
}
