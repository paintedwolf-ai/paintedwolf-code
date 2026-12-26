package repochange

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/testutil"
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
		r.debounce.delay = 5 * time.Second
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
		go w.loop(ctx, nil)
		t.Cleanup(func() { w.close() })
		for i := range 20 {
			fw.events <- fsnotify.Event{Name: filepath.Join(key, fmt.Sprintf("burst-%02d.go", i)), Op: fsnotify.Create}
		}
		flushCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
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
	if got := r.SettleStatus(ctx, root, 5*time.Second); got != SettleQuiet {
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
	r.debounce.delay = 5 * time.Second
	r.debounce.mu.Unlock()

	const burstCount = 20
	wantFiles := make([]string, burstCount)
	for i := range burstCount {
		name := fmt.Sprintf("burst-%02d.go", i)
		wantFiles[i] = name
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(root, name), []byte(fmt.Sprintf("package p // %d\n", i)), 0o600))
	}

	// No sleep between the burst writes and the flush barrier.
	flushCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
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
	r.debounce.delay = 5 * time.Second
	r.debounce.mu.Unlock()

	r.Ensure(ctx, root)
	want := SettleQuiet
	if !PlatformBarrierOrdered {
		want = SettleUnproven
	}
	if got := r.SettleStatus(ctx, root, 2*time.Second); got != want {
		t.Fatalf("SettleStatus immediately after Ensure = %v, want %v", got, want)
	}
	testutil.WaitFor(t, "watcher coverage complete after SettleStatus expedited startup", func() bool {
		return r.Coverage(root).Complete
	})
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
		go w.loop(ctx, nil)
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
		if got := r.SettleStatus(ctx, root, 120*time.Millisecond); got != SettleQuiet {
			t.Fatalf("SettleStatus = %v, want SettleQuiet", got)
		}
	})

	t.Run("healthy unproven stream drains syncCh and debouncer", func(t *testing.T) {
		r := newWatcherRegistry()
		t.Cleanup(r.CloseAll)
		w, _ := newStubBarrierWatcher(t, ctx, r, key, SettleUnproven, true)
		r.byDir[key] = w
		if got := r.SettleStatus(ctx, root, 120*time.Millisecond); got != SettleUnproven {
			t.Fatalf("SettleStatus = %v, want SettleUnproven", got)
		}
	})

	t.Run("unresponsive loop fails closed even on unproven stream", func(t *testing.T) {
		r := newWatcherRegistry()
		t.Cleanup(r.CloseAll)
		w, _ := newStubBarrierWatcher(t, ctx, r, key, SettleUnproven, false)
		r.byDir[key] = w
		if got := r.SettleStatus(ctx, root, 40*time.Millisecond); got != SettleUnsettled {
			t.Fatalf("SettleStatus without live loop = %v, want SettleUnsettled", got)
		}
	})

	t.Run("closed watcher fails closed", func(t *testing.T) {
		r := newWatcherRegistry()
		t.Cleanup(r.CloseAll)
		w, _ := newStubBarrierWatcher(t, ctx, r, key, SettleUnproven, true)
		r.byDir[key] = w
		w.close()
		if got := r.SettleStatus(ctx, root, 40*time.Millisecond); got != SettleUnsettled {
			t.Fatalf("SettleStatus on closed watcher = %v, want SettleUnsettled", got)
		}
	})

	t.Run("stream error reports unproven", func(t *testing.T) {
		r := newWatcherRegistry()
		t.Cleanup(r.CloseAll)
		w, fw := newStubBarrierWatcher(t, ctx, r, key, SettleQuiet, true)
		r.byDir[key] = w
		fw.errs <- fmt.Errorf("stream fault")
		if got := r.SettleStatus(ctx, root, 80*time.Millisecond); got != SettleUnproven {
			t.Fatalf("SettleStatus after stream error = %v, want SettleUnproven", got)
		}
	})

	t.Run("caller cancellation fails closed", func(t *testing.T) {
		r := newWatcherRegistry()
		t.Cleanup(r.CloseAll)
		w, _ := newStubBarrierWatcher(t, ctx, r, key, SettleUnproven, true)
		r.byDir[key] = w
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if got := r.SettleStatus(canceled, root, 40*time.Millisecond); got != SettleUnsettled {
			t.Fatalf("SettleStatus with canceled caller ctx = %v, want SettleUnsettled", got)
		}
	})
}

func TestSettleStatusEnforcesSingleDeadlineOnBlockedDelivery(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	key, err := filepath.Abs(root)
	testutil.FailErr(t, "abs root", err)

	t.Run("blocked observer delivery fails closed within single maxWait budget", func(t *testing.T) {
		r := newWatcherRegistry()
		t.Cleanup(r.CloseAll)
		w, _ := newStubBarrierWatcher(t, ctx, r, key, SettleUnproven, true)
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

		const maxWait = 120 * time.Millisecond
		started := time.Now()
		if got := r.SettleStatus(ctx, root, maxWait); got != SettleUnsettled {
			t.Fatalf("SettleStatus with blocked observer = %v, want SettleUnsettled", got)
		}
		if elapsed := time.Since(started); elapsed > maxWait+DefaultDebounce/2 {
			t.Fatalf("blocked SettleStatus elapsed %v exceeded single maxWait budget %v", elapsed, maxWait)
		}
	})

	t.Run("late completion after maxWait expiry still returns SettleUnsettled", func(t *testing.T) {
		r := newWatcherRegistry()
		t.Cleanup(r.CloseAll)
		w, _ := newStubBarrierWatcher(t, ctx, r, key, SettleQuiet, true)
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

		// Release just after maxWait expires so both <-done and <-settleCtx.Done()
		// can be selectable; SettleStatus must enforce settleCtx.Err().
		const maxWait = 20 * time.Millisecond
		time.AfterFunc(maxWait+5*time.Millisecond, func() {
			select {
			case <-release:
			default:
				close(release)
			}
		})
		if got := r.SettleStatus(ctx, root, maxWait); got != SettleUnsettled {
			t.Fatalf("SettleStatus with late completion = %v, want SettleUnsettled", got)
		}
	})
}

func awaitDeliveryEntered(t testing.TB, entered <-chan struct{}, cleanup func()) {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-entered:
	case <-timer.C:
		if cleanup != nil {
			cleanup()
		}
		t.Fatal("blocked delivery observer did not enter within 5s")
	case <-t.Context().Done():
		if cleanup != nil {
			cleanup()
		}
		t.Fatalf("test context ended before blocked delivery observer entered: %v", t.Context().Err())
	}
}
