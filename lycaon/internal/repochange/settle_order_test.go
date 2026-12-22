package repochange

import (
	"context"
	"errors"
	"fmt"
	"go/constant"
	"go/types"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/tools/go/packages"
)

// TestFlushOrdersBurstEditsIntoDebouncerBeforeBarrierAcknowledges is a
// white-box ordering test (Decision 108): a burst of user-tree writes made
// immediately before w.flushStatus(ctx) must all be present in the debouncer the
// instant the barrier acknowledges, with no sentinel path leaking through.
func TestFlushOrdersBurstEditsIntoDebouncerBeforeBarrierAcknowledges(t *testing.T) {
	if !PlatformBarrierOrdered {
		// macOS fseventsd does not guarantee ordered barriers; exercise the
		// flushStatus -> debouncer ordering contract with a controlled ordered
		// platform watcher on Darwin.
		ctx := t.Context()
		root := t.TempDir()
		key, err := filepath.Abs(root)
		testutil.FailErr(t, "abs root", err)
		r := newWatcherRegistry()
		t.Cleanup(r.CloseAll)
		r.debounce.mu.Lock()
		r.debounce.delay = time.Hour
		r.debounce.mu.Unlock()
		fw := &stubBarrierWatcher{
			events: make(chan fsnotify.Event, 32),
			resync: make(chan struct{}, 4),
			errs:   make(chan error, 4),
			flush:  func(context.Context) SettleStatus { return SettleQuiet },
		}
		w := &worktreeWatcher{
			root: key, scope: sourcescope.New(key, sourcescope.Options{}), watcher: fw, done: make(chan struct{}),
			watched: map[string]int{key: 0}, syncCh: make(chan chan SettleStatus), debounce: r.debounce,
		}
		go w.loop(ctx)
		t.Cleanup(func() { w.close() })
		for i := range 20 {
			fw.events <- fsnotify.Event{Name: filepath.Join(key, fmt.Sprintf("burst-%02d.go", i)), Op: fsnotify.Create}
		}
		flushCtx, _ := settleTestBudget(t)
		if got := w.flushStatus(flushCtx); got != SettleQuiet {
			t.Fatalf("flushStatus = %v, want SettleQuiet", got)
		}
		debounceKey := physicalDir(root)
		r.debounce.mu.Lock()
		ent := r.debounce.pending[debounceKey]
		gotCount := 0
		if ent != nil {
			gotCount = len(ent.changes)
		}
		r.debounce.mu.Unlock()
		if gotCount != 20 {
			t.Fatalf("debouncer pending changes = %d, want 20", gotCount)
		}
		return
	}
	ctx := t.Context()
	root := t.TempDir()

	r := newWatcherRegistry()
	t.Cleanup(r.CloseAll)

	r.Ensure(ctx, root)
	r.Seed(ctx, root, []WatchDirectory{{Path: root, EntryCount: 0}})
	testutil.WaitFor(t, "watcher coverage complete", func() bool { return r.Coverage(root).Complete })
	waitCtx, maxWait := settleTestBudget(t)
	if got := r.SettleStatus(waitCtx, root, maxWait); got != SettleQuiet {
		t.Fatalf("initial watcher setup settle = %v, want SettleQuiet", got)
	}

	key, err := filepath.Abs(root)
	testutil.FailErr(t, "abs root", err)

	r.mu.Lock()
	w := r.byDir[key]
	r.mu.Unlock()
	if w == nil {
		t.Fatalf("watcher missing for %s", key)
	}

	// Hold back debounce delivery so we can inspect debouncer.pending directly
	// the instant w.flushStatus(ctx) acknowledges.
	r.debounce.flush(ctx)
	r.debounce.mu.Lock()
	r.debounce.delay = time.Hour
	r.debounce.mu.Unlock()

	const burstCount = 20
	wantFiles := make([]string, burstCount)
	for i := range burstCount {
		name := fmt.Sprintf("burst-%02d.go", i)
		wantFiles[i] = name
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(root, name), []byte(fmt.Sprintf("package p // %d\n", i)), 0o600))
	}

	// No sleep between the burst writes and the flush barrier.
	flushCtx, _ := settleTestBudget(t)
	if got := w.flushStatus(flushCtx); got != SettleQuiet {
		t.Fatalf("flushStatus = %v, want SettleQuiet", got)
	}

	// Immediately inspect debouncer.pending: every burst file must already be recorded.
	debounceKey := physicalDir(root)
	r.debounce.mu.Lock()
	ent := r.debounce.pending[debounceKey]
	var changes map[string]WorktreeChangeKind
	if ent != nil {
		changes = make(map[string]WorktreeChangeKind, len(ent.changes))
		for p, k := range ent.changes {
			changes[p] = k
		}
	}
	r.debounce.mu.Unlock()

	if len(changes) == 0 {
		t.Fatalf("debouncer pending[%s] is empty immediately after w.flush acknowledged", debounceKey)
	}
	for p := range changes {
		if strings.Contains(p, "pw-fsevents-barrier-") || strings.Contains(p, "pw-inotify-barrier-") || strings.HasPrefix(filepath.Base(p), "s-") {
			t.Fatalf("sentinel path leaked into debouncer changes: %q (all=%v)", p, changes)
		}
	}
	if changes["."] == WorktreeChangeResync {
		return
	}
	var missing []string
	for _, name := range wantFiles {
		if _, ok := changes[name]; !ok {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		t.Fatalf("missing %d/%d burst edits in debouncer when barrier acknowledged: missing=%v got=%v",
			len(missing), burstCount, missing, changes)
	}
}

type stubBarrierWatcher struct {
	events chan fsnotify.Event
	resync chan struct{}
	errs   chan error
	flush  func(context.Context) SettleStatus
}

func (s *stubBarrierWatcher) Add(string) error                    { return nil }
func (s *stubBarrierWatcher) Remove(string) error                 { return nil }
func (s *stubBarrierWatcher) Close() error                        { return nil }
func (s *stubBarrierWatcher) WatchList() []string                 { return nil }
func (s *stubBarrierWatcher) HasWatch(string) bool                { return true }
func (s *stubBarrierWatcher) EventChannel() <-chan fsnotify.Event { return s.events }
func (s *stubBarrierWatcher) ResyncChannel() <-chan struct{}      { return s.resync }
func (s *stubBarrierWatcher) ErrorChannel() <-chan error          { return s.errs }
func (s *stubBarrierWatcher) Flush(ctx context.Context) SettleStatus {
	return s.flush(ctx)
}

func TestSettleStatusExpeditesStartingWatcherLoop(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()

	r := newWatcherRegistry()
	t.Cleanup(r.CloseAll)
	r.debounce.mu.Lock()
	r.debounce.delay = time.Hour
	r.debounce.mu.Unlock()

	r.Ensure(ctx, root)
	want := SettleQuiet
	if !PlatformBarrierOrdered {
		want = SettleUnproven
	}
	waitCtx, maxWait := settleTestBudget(t)
	if got := r.SettleStatus(waitCtx, root, maxWait); got != want {
		t.Fatalf("SettleStatus immediately after Ensure = %v, want %v", got, want)
	}
	if !r.Coverage(root).Complete {
		t.Fatal("watcher coverage still incomplete after SettleStatus expedited startup")
	}
}

func newStubBarrierWatcher(t *testing.T, ctx context.Context, r *watcherRegistry, key string, flushStatus SettleStatus, startLoop bool) (*worktreeWatcher, *stubBarrierWatcher) {
	t.Helper()
	fw := &stubBarrierWatcher{
		events: make(chan fsnotify.Event, 4),
		resync: make(chan struct{}, 4),
		errs:   make(chan error, 4),
		flush:  func(context.Context) SettleStatus { return flushStatus },
	}
	w := &worktreeWatcher{
		root:     key,
		watcher:  fw,
		done:     make(chan struct{}),
		watched:  map[string]int{key: 0},
		syncCh:   make(chan chan SettleStatus),
		debounce: r.debounce,
	}
	if startLoop {
		go w.loop(ctx)
		t.Cleanup(func() { w.close() })
	}
	return w, fw
}

func TestSettleStatusPreservesSingleBudgetAndFailClosedInvariants(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	key, err := filepath.Abs(root)
	testutil.FailErr(t, "abs root", err)

	t.Run("healthy ordered stream reports quiet", func(t *testing.T) {
		r := newWatcherRegistry()
		t.Cleanup(r.CloseAll)
		w, _ := newStubBarrierWatcher(t, ctx, r, key, SettleQuiet, true)
		r.byDir[key] = w
		waitCtx, maxWait := settleTestBudget(t)
		if got := r.SettleStatus(waitCtx, root, maxWait); got != SettleQuiet {
			t.Fatalf("SettleStatus = %v, want SettleQuiet", got)
		}
	})

	t.Run("healthy unproven stream drains syncCh and debouncer", func(t *testing.T) {
		r := newWatcherRegistry()
		t.Cleanup(r.CloseAll)
		w, _ := newStubBarrierWatcher(t, ctx, r, key, SettleUnproven, true)
		r.byDir[key] = w
		waitCtx, maxWait := settleTestBudget(t)
		if got := r.SettleStatus(waitCtx, root, maxWait); got != SettleUnproven {
			t.Fatalf("SettleStatus = %v, want SettleUnproven", got)
		}
	})

	t.Run("unresponsive loop fails closed even on unproven stream", func(t *testing.T) {
		r := newWatcherRegistry()
		t.Cleanup(r.CloseAll)
		w, fw := newStubBarrierWatcher(t, ctx, r, key, SettleUnproven, false)
		r.byDir[key] = w
		waitCtx, maxWait := settleTestBudget(t)
		cancelCtx, cancel := context.WithCancel(waitCtx)
		defer cancel()
		fw.flush = func(context.Context) SettleStatus {
			cancel()
			return SettleUnproven
		}
		if got := r.SettleStatus(cancelCtx, root, maxWait); got != SettleUnsettled {
			t.Fatalf("SettleStatus without live loop = %v, want SettleUnsettled", got)
		}
	})

	t.Run("closed watcher fails closed", func(t *testing.T) {
		r := newWatcherRegistry()
		t.Cleanup(r.CloseAll)
		w, _ := newStubBarrierWatcher(t, ctx, r, key, SettleUnproven, true)
		r.byDir[key] = w
		w.close()
		waitCtx, maxWait := settleTestBudget(t)
		if got := r.SettleStatus(waitCtx, root, maxWait); got != SettleUnsettled {
			t.Fatalf("SettleStatus on closed watcher = %v, want SettleUnsettled", got)
		}
	})

	t.Run("stream error reports interrupted", func(t *testing.T) {
		r := newWatcherRegistry()
		t.Cleanup(r.CloseAll)
		w, fw := newStubBarrierWatcher(t, ctx, r, key, SettleQuiet, true)
		r.byDir[key] = w
		fw.errs <- fmt.Errorf("stream fault")
		waitCtx, maxWait := settleTestBudget(t)
		if got := r.SettleStatus(waitCtx, root, maxWait); got != SettleInterrupted {
			t.Fatalf("SettleStatus after stream error = %v, want SettleInterrupted", got)
		}
	})

	t.Run("caller cancellation fails closed", func(t *testing.T) {
		r := newWatcherRegistry()
		t.Cleanup(r.CloseAll)
		w, _ := newStubBarrierWatcher(t, ctx, r, key, SettleUnproven, true)
		r.byDir[key] = w
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		_, maxWait := settleTestBudget(t)
		if got := r.SettleStatus(canceled, root, maxWait); got != SettleUnsettled {
			t.Fatalf("SettleStatus with canceled caller ctx = %v, want SettleUnsettled", got)
		}
	})
}

func TestSettleStatusEnforcesSingleDeadlineOnBlockedDelivery(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	key, err := filepath.Abs(root)
	testutil.FailErr(t, "abs root", err)

	t.Run("blocked observer delivery fails closed on cancellation", func(t *testing.T) {
		r := newWatcherRegistry()
		t.Cleanup(r.CloseAll)
		flushed := make(chan struct{})
		w, fw := newStubBarrierWatcher(t, ctx, r, key, SettleUnproven, true)
		fw.flush = func(context.Context) SettleStatus {
			close(flushed)
			return SettleUnproven
		}
		r.byDir[key] = w

		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		unregister := RegisterObserver(func(_ context.Context, ev Event) {
			if filepath.Clean(ev.ProjectDir) != filepath.Clean(key) {
				return
			}
			once.Do(func() { close(entered) })
			<-release
		})
		t.Cleanup(func() {
			close(release)
			unregister()
		})
		r.debounce.NotifyWorktreeChanges(ctx, key, []WorktreeChange{{Path: "a.go", Kind: WorktreeChangeContent}}, SourceWatcher)
		r.debounce.expedite(key)
		awaitDeliveryEntered(t, entered, func() {
			select {
			case <-release:
			default:
				close(release)
			}
			unregister()
		})

		waitCtx, maxWait := settleTestBudget(t)
		settleCtx, cancel := context.WithCancel(waitCtx)
		defer cancel()
		resultCh := make(chan SettleStatus, 1)
		go func() {
			resultCh <- r.SettleStatus(settleCtx, root, maxWait)
		}()
		testutil.AwaitClosed(t, "flush barrier entered before cancellation", flushed)
		cancel()
		select {
		case got := <-resultCh:
			if got != SettleUnsettled {
				t.Fatalf("SettleStatus with blocked observer = %v, want SettleUnsettled", got)
			}
		case <-waitCtx.Done():
			t.Fatalf("SettleStatus did not fail closed on cancellation: %v", waitCtx.Err())
		}
	})

	t.Run("late completion after cancellation still returns SettleUnsettled", func(t *testing.T) {
		r := newWatcherRegistry()
		t.Cleanup(r.CloseAll)
		flushed := make(chan struct{})
		w, fw := newStubBarrierWatcher(t, ctx, r, key, SettleQuiet, true)
		fw.flush = func(context.Context) SettleStatus {
			close(flushed)
			return SettleQuiet
		}
		r.byDir[key] = w

		waitCtx, maxWait := settleTestBudget(t)
		settleCtx, cancel := context.WithCancel(waitCtx)
		defer cancel()

		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		unregister := RegisterObserver(func(_ context.Context, ev Event) {
			if filepath.Clean(ev.ProjectDir) != filepath.Clean(key) {
				return
			}
			once.Do(func() { close(entered) })
			<-release
			// Cancel settleCtx before returning so settleCtx.Done() is already
			// closed when the delivery's done channel closes.
			cancel()
		})
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
			unregister()
		})

		r.debounce.NotifyWorktreeChanges(ctx, key, []WorktreeChange{{Path: "late.go", Kind: WorktreeChangeContent}}, SourceWatcher)
		r.debounce.expedite(key)
		awaitDeliveryEntered(t, entered, func() {
			select {
			case <-release:
			default:
				close(release)
			}
			unregister()
		})

		resultCh := make(chan SettleStatus, 1)
		go func() {
			resultCh <- r.SettleStatus(settleCtx, root, maxWait)
		}()
		testutil.AwaitClosed(t, "flush barrier entered before late observer completion", flushed)
		close(release)
		select {
		case got := <-resultCh:
			if got != SettleUnsettled {
				t.Fatalf("SettleStatus with late completion = %v, want SettleUnsettled", got)
			}
		case <-waitCtx.Done():
			t.Fatalf("SettleStatus did not return after late observer completion: %v", waitCtx.Err())
		}
	})
}

func settleTestBudget(t testing.TB) (context.Context, time.Duration) {
	t.Helper()
	ctx := t.Context()
	if deadline, ok := testutil.WaitDeadline(t); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		t.Cleanup(cancel)
	}
	return ctx, time.Duration(math.MaxInt64)
}

func awaitDeliveryEntered(t testing.TB, entered <-chan struct{}, cleanup func()) {
	t.Helper()
	waitCtx, _ := settleTestBudget(t)
	select {
	case <-entered:
	case <-waitCtx.Done():
		if cleanup != nil {
			cleanup()
		}
		t.Fatalf("test deadline ended before blocked delivery observer entered: %v", waitCtx.Err())
	}
}

func TestSettleStatusDistinguishesHealthyUnorderedFromStreamInterruption(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	key, err := filepath.Abs(root)
	if err != nil {
		t.Fatalf("abs root: %v", err)
	}

	t.Run("healthy unordered stream drains observers without claiming ordering", func(t *testing.T) {
		r := newWatcherRegistry()
		t.Cleanup(r.CloseAll)
		w, _ := newStubBarrierWatcher(t, ctx, r, key, SettleUnproven, true)
		r.byDir[key] = w

		var mu sync.Mutex
		var observed []string
		unregister := RegisterObserver(func(_ context.Context, ev Event) {
			if filepath.Clean(ev.ProjectDir) != filepath.Clean(key) {
				return
			}
			mu.Lock()
			for _, change := range ev.Changes {
				observed = append(observed, change.Path)
			}
			mu.Unlock()
		})
		t.Cleanup(unregister)

		r.debounce.NotifyWorktreeChanges(ctx, key, []WorktreeChange{{Path: "healthy.go", Kind: WorktreeChangeContent}}, SourceWatcher)
		waitCtx, maxWait := settleTestBudget(t)
		if got := r.SettleStatus(waitCtx, root, maxWait); got != SettleUnproven {
			t.Fatalf("SettleStatus(healthy unordered) = %v, want SettleUnproven", got)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(observed) != 1 || observed[0] != "healthy.go" {
			t.Fatalf("healthy unordered settle did not drain observer: observed=%v", observed)
		}
	})

	t.Run("overflow error during flush reports interrupted", func(t *testing.T) {
		r := newWatcherRegistry()
		t.Cleanup(r.CloseAll)
		w, fw := newStubBarrierWatcher(t, ctx, r, key, SettleUnproven, true)
		fw.flush = func(context.Context) SettleStatus {
			fw.errs <- fsnotify.ErrEventOverflow
			testutil.WaitFor(t, "stream error processed during flush", func() bool {
				w.mu.Lock()
				defer w.mu.Unlock()
				return w.streamErrors > 0
			})
			return SettleUnproven
		}
		r.byDir[key] = w

		waitCtx, maxWait := settleTestBudget(t)
		if got := r.SettleStatus(waitCtx, root, maxWait); got != SettleInterrupted {
			t.Fatalf("SettleStatus(overflow during flush) = %v, want SettleInterrupted", got)
		}
	})

	t.Run("buffered error drained during sync reports interrupted", func(t *testing.T) {
		r := newWatcherRegistry()
		t.Cleanup(r.CloseAll)
		w, fw := newStubBarrierWatcher(t, ctx, r, key, SettleUnproven, true)
		fw.flush = func(context.Context) SettleStatus {
			fw.errs <- errors.New("stream fault during drain")
			return SettleUnproven
		}
		r.byDir[key] = w

		waitCtx, maxWait := settleTestBudget(t)
		if got := r.SettleStatus(waitCtx, root, maxWait); got != SettleInterrupted {
			t.Fatalf("SettleStatus(error in drain) = %v, want SettleInterrupted", got)
		}
	})

	t.Run("prior faulted stream reports interrupted", func(t *testing.T) {
		r := newWatcherRegistry()
		t.Cleanup(r.CloseAll)
		w, _ := newStubBarrierWatcher(t, ctx, r, key, SettleUnproven, true)
		w.mu.Lock()
		w.faulted = true
		w.mu.Unlock()
		r.byDir[key] = w

		waitCtx, maxWait := settleTestBudget(t)
		if got := r.SettleStatus(waitCtx, root, maxWait); got != SettleInterrupted {
			t.Fatalf("SettleStatus(prior fault) = %v, want SettleInterrupted", got)
		}
	})
}

// TestSettleStatusCountCoversAllDeclaredStatuses discovers every typed
// SettleStatus constant across all production files in internal/repochange via
// go/packages + go/types and verifies that [0, SettleStatusCount) covers the
// exact set of declared values with no gaps or out-of-range statuses.
func TestSettleStatusCountCoversAllDeclaredStatuses(t *testing.T) {
	t.Parallel()
	pkgs, err := packages.Load(&packages.Config{
		Mode: packages.NeedTypes | packages.NeedTypesInfo,
	}, ".")
	testutil.FailErr(t, "load repochange package types", err)
	if len(pkgs) != 1 {
		t.Fatalf("loaded %d packages for '.', want 1", len(pkgs))
	}
	if len(pkgs[0].Errors) > 0 {
		t.Fatalf("package load errors: %v", pkgs[0].Errors)
	}
	scope := pkgs[0].Types.Scope()
	statusObj := scope.Lookup("SettleStatus")
	if statusObj == nil {
		t.Fatal("SettleStatus type not found in repochange package scope")
	}
	statusType := statusObj.Type()

	declared := map[int64][]string{}
	var violations []string
	for _, name := range scope.Names() {
		if name == "SettleStatusCount" {
			continue
		}
		c, ok := scope.Lookup(name).(*types.Const)
		if !ok || !types.Identical(c.Type(), statusType) {
			continue
		}
		val, exact := constant.Int64Val(c.Val())
		if !exact {
			violations = append(violations, fmt.Sprintf("%s: non-int64 constant value %v", name, c.Val()))
			continue
		}
		declared[val] = append(declared[val], name)
		if val < 0 || val >= int64(SettleStatusCount) {
			violations = append(violations, fmt.Sprintf("%s = %d is outside [0, SettleStatusCount=%d)", name, val, SettleStatusCount))
		}
	}
	if len(declared) < 2 {
		t.Fatalf("incomplete SettleStatus constant discovery: found %d value(s): %v", len(declared), declared)
	}
	for v := int64(0); v < int64(SettleStatusCount); v++ {
		if len(declared[v]) == 0 {
			violations = append(violations, fmt.Sprintf("SettleStatus(%d) has no declared typed constant in internal/repochange", v))
		}
	}
	if len(violations) > 0 {
		t.Fatalf("SettleStatus domain coverage violations:\n%s", strings.Join(violations, "\n"))
	}
}
