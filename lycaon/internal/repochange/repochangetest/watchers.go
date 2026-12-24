// Package repochangetest provides scoped fixtures over real repository-change resources.
package repochangetest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
)

func Acquire(t testing.TB) {
	t.Helper()
	release := repochange.AcquireWatcherLifetime()
	t.Cleanup(func() {
		// t.Context is already canceled during cleanup; the test deadline bounds release.
		ctx := context.Background()
		if deadline, ok := testutil.WaitDeadline(t); ok {
			var cancel context.CancelFunc
			ctx, cancel = context.WithDeadline(ctx, deadline)
			defer cancel()
		}
		if err := release(ctx); err != nil {
			t.Errorf("release repository-change fixture: %v", err)
		}
	})
}

// Suite acquires streams before TestMain runs and returns its final cleanup.
// Cleanup is bounded by the test binary's shared run deadline when available,
// because testing.M.Run stops Go's timeout alarm before returning.
func Suite() func() {
	started := time.Now()
	release := repochange.AcquireWatcherLifetime()
	return suiteCleanup(started, release, testutil.SuiteDeadline)
}

func suiteCleanup(started time.Time, release func(context.Context) error, deadlineFn func(time.Time) (time.Time, bool)) func() {
	return func() {
		ctx := context.Background()
		deadline, bounded := deadlineFn(started)
		if bounded {
			var cancel context.CancelFunc
			ctx, cancel = context.WithDeadline(ctx, deadline)
			defer cancel()
		}
		if err := release(ctx); err != nil {
			if bounded {
				panic(fmt.Errorf("release repository-change suite after %s (deadline %s): %w", time.Since(started).Round(time.Millisecond), deadline.Format(time.RFC3339), err))
			}
			panic(fmt.Errorf("release repository-change suite: %w", err))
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
	SettleRootStatus(t, root)
}

// deadlineContext returns a context bounded by testutil.WaitDeadline(t) when set.
func deadlineContext(t testing.TB) context.Context {
	t.Helper()
	ctx := t.Context()
	if deadline, ok := testutil.WaitDeadline(t); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		t.Cleanup(cancel)
	}
	return ctx
}

// SettleRootStatus settles root using the shared test deadline for hang protection.
func SettleRootStatus(t testing.TB, root string) repochange.SettleStatus {
	t.Helper()
	return repochange.SettleRootStatus(deadlineContext(t), root, time.Duration(math.MaxInt64))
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
// with a diagnostic message and releasing the hold if the shared test deadline
// expires before entry.
func AwaitDeliveryHeld(t testing.TB, entered <-chan struct{}, release func()) {
	t.Helper()
	if err := awaitDeliveryHeld(deadlineContext(t), entered, release, time.Duration(math.MaxInt64)); err != nil {
		t.Fatal(err)
	}
}

// ErrDeliveryHoldTimeout reports that a blocked delivery observer did not enter
// before the await timeout elapsed.
var ErrDeliveryHoldTimeout = errors.New("blocked delivery observer did not enter")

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
		return fmt.Errorf("%w within %s", ErrDeliveryHoldTimeout, timeout)
	case <-ctx.Done():
		if release != nil {
			release()
		}
		return fmt.Errorf("test context ended before blocked delivery observer entered: %w", ctx.Err())
	}
}

// ControlStream replaces kernel events with explicit notifications for this root.
// Set the barrier result before starting the watch.
func ControlStream(t testing.TB, root string, barrier repochange.SettleStatus) {
	t.Helper()
	key := repochange.PhysicalKey(root)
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

// RebindableWatch opens a workspace through an alias. Its replacement has a
// different physical directory and registration, but the same initial epoch.
func RebindableWatch(t testing.TB) (root string, replace func()) {
	t.Helper()
	dir := t.TempDir()
	parent := RecordDeliveries(t, dir)
	Watch(t, dir)
	binding := filepath.Join(dir, "current")
	root = filepath.Join(binding, "project")
	bind := func(name string) {
		t.Helper()
		// The parent stream delivering the new workspace proves its creation
		// precedes the workspace stream, so no setup event can look like an edit.
		fixture := parent.Begin()
		fixture.Mkdir(t, filepath.Join(name, "project"))
		fixture.Symlink(t, filepath.Join(dir, name), "current")
		fixture.Await(t)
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
		detach := parent.Begin()
		detach.Remove(t, "current")
		detach.Await(t)
		bind("second")
		after := repochange.Coverage(root)
		if !after.Complete || after.Continuity() == 0 || watch.SameContinuity(after) || !repochange.EpochCurrent(root, epoch) {
			t.Fatalf("replacement did not preserve epoch %v with a different stream: before=%+v after=%+v", epoch, watch, after)
		}
	}
}

func checkSettleWatch(status repochange.SettleStatus, barrierOrdered bool, cov repochange.WatchCoverage) error {
	if status == repochange.SettleInterrupted {
		return fmt.Errorf("watcher stream interrupted during settle (coverage=%+v)", cov)
	}
	if !cov.Watching || !cov.Complete || cov.Faulted {
		return fmt.Errorf("watcher coverage not healthy (status=%v coverage=%+v)", status, cov)
	}
	if barrierOrdered {
		if status != repochange.SettleQuiet {
			return fmt.Errorf("ordered watcher did not prove quiet: status=%v", status)
		}
		return nil
	}
	if status != repochange.SettleQuiet && status != repochange.SettleUnproven {
		return fmt.Errorf("unordered watcher did not settle: status=%v", status)
	}
	return nil
}

// SettleWatch requires a healthy watcher settle and observer delivery. Ordered
// platforms must prove SettleQuiet; unordered platforms accept SettleUnproven
// only when the stream remained uninterrupted and coverage stayed intact. The
// harness controls cancellation, including tests without a wall deadline.
func SettleWatch(t testing.TB, root string) {
	t.Helper()
	status := SettleRootStatus(t, root)
	if err := checkSettleWatch(status, repochange.PlatformBarrierOrdered, repochange.Coverage(root)); err != nil {
		t.Fatalf("settle %q: %v", root, err)
	}
}
