package repochange

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/lycaon/lycaon/internal/testutil"
)

func absCleanForTest(t *testing.T, path string) string {
	t.Helper()
	abs, err := filepath.Abs(path)
	testutil.FailErr(t, "abs "+path, err)
	return filepath.Clean(abs)
}

func assertWatcherClosed(t *testing.T, desc string, w *worktreeWatcher) {
	t.Helper()
	select {
	case <-w.done:
	default:
		t.Fatalf("%s: watcher still open", desc)
	}
}

func newManualBudgetedRegistry(t *testing.T, budget int) *watcherRegistry {
	t.Helper()
	reg := newBudgetedRegistry(budget)
	reg.debounce = newManualDebouncer()
	t.Cleanup(reg.CloseAll)
	return reg
}

func TestAliasRemovalClosesOriginallyBoundWatcher(t *testing.T) {
	base := t.TempDir()
	dirA := filepath.Join(base, "a")
	link := filepath.Join(base, "link")
	testutil.FailErr(t, "mkdir a", os.MkdirAll(dirA, 0o755))
	testutil.FailErr(t, "symlink link->a", os.Symlink(dirA, link))

	reg := newManualBudgetedRegistry(t, 4096)

	reg.Ensure(t.Context(), link)
	reg.mu.Lock()
	wA := reg.byDir[rootKey(dirA)]
	reg.mu.Unlock()
	if wA == nil {
		t.Fatal("watcher for target A was not bound through alias")
	}

	testutil.FailErr(t, "remove alias", os.Remove(link))
	reg.CloseRoot(link)

	assertWatcherClosed(t, "originally bound watcher closed after alias removal", wA)
	if reg.Coverage(dirA).Watching || reg.Coverage(link).Watching {
		t.Fatalf("expected coverage closed after alias removal: A=%+v link=%+v",
			reg.Coverage(dirA), reg.Coverage(link))
	}
	if spent := reg.spentForTest(); spent != 0 {
		t.Fatalf("descriptor budget leaked after alias removal close: spent=%d, want 0", spent)
	}
}

func TestAliasRetargetCloseRetiresOldWatcherAndPreservesNewTarget(t *testing.T) {
	base := t.TempDir()
	dirA := filepath.Join(base, "a")
	dirB := filepath.Join(base, "b")
	link := filepath.Join(base, "link")
	testutil.FailErr(t, "mkdir a", os.MkdirAll(dirA, 0o755))
	testutil.FailErr(t, "mkdir b", os.MkdirAll(dirB, 0o755))
	testutil.FailErr(t, "symlink link->a", os.Symlink(dirA, link))

	reg := newManualBudgetedRegistry(t, 4096)

	reg.Ensure(t.Context(), link)
	reg.Ensure(t.Context(), dirB)
	reg.mu.Lock()
	wA := reg.byDir[rootKey(dirA)]
	wB := reg.byDir[rootKey(dirB)]
	reg.mu.Unlock()
	if wA == nil || wB == nil || wA == wB {
		t.Fatalf("expected distinct watchers for A and B: wA=%p wB=%p", wA, wB)
	}

	testutil.FailErr(t, "remove link->a", os.Remove(link))
	testutil.FailErr(t, "retarget link->b", os.Symlink(dirB, link))

	reg.CloseRoot(link)

	assertWatcherClosed(t, "old watcher A closed when retargeted alias closed", wA)
	if reg.Coverage(dirA).Watching {
		t.Fatal("target A remained watched after closing its retargeted alias")
	}
	reg.mu.Lock()
	survivingB := reg.byDir[rootKey(dirB)]
	reg.mu.Unlock()
	if survivingB != wB || !reg.Coverage(dirB).Watching || !reg.Coverage(link).Watching {
		t.Fatalf("unrelated watcher B was disturbed by closing retargeted alias: surviving=%p want=%p covB=%+v",
			survivingB, wB, reg.Coverage(dirB))
	}

	reg.CloseRoot(dirB)
	assertWatcherClosed(t, "watcher B closed on direct CloseRoot", wB)
	if spent := reg.spentForTest(); spent != 0 {
		t.Fatalf("descriptor budget leaked after closing B: spent=%d, want 0", spent)
	}
}

func TestAliasRetargetReEnsureClosesOldWatcherAndPreventsCrossDelivery(t *testing.T) {
	base := t.TempDir()
	dirA := filepath.Join(base, "a")
	dirB := filepath.Join(base, "b")
	link := filepath.Join(base, "link")
	testutil.FailErr(t, "mkdir a", os.MkdirAll(dirA, 0o755))
	testutil.FailErr(t, "mkdir b", os.MkdirAll(dirB, 0o755))
	testutil.FailErr(t, "symlink link->a", os.Symlink(dirA, link))

	reg := newManualBudgetedRegistry(t, 4096)

	reg.Ensure(t.Context(), link)
	reg.debounce.flush(t.Context())
	reg.mu.Lock()
	wA := reg.byDir[rootKey(dirA)]
	reg.mu.Unlock()
	if wA == nil {
		t.Fatal("watcher A not bound")
	}

	testutil.FailErr(t, "remove link->a", os.Remove(link))
	testutil.FailErr(t, "retarget link->b", os.Symlink(dirB, link))

	wantLink := absCleanForTest(t, link)
	wantB := absCleanForTest(t, dirB)
	epochBBefore := CurrentEpoch(dirB)
	var mu sync.Mutex
	var misattributed []Event
	t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
		if ev.Kind != WorktreeChanged || !slices.Contains(ev.Sources(), SourceWatcher) {
			return
		}
		if ev.ProjectDir == wantLink || ev.ProjectDir == wantB {
			mu.Lock()
			misattributed = append(misattributed, ev)
			mu.Unlock()
		}
	}))

	// Deterministically replay an event on the old watcher A after link retargeted to B.
	wA.handleWatcherEvent(t.Context(), fsnotify.Event{Name: filepath.Join(link, "stale.go"), Op: fsnotify.Write})
	reg.debounce.flush(t.Context())

	if got := CurrentEpoch(dirB); got != epochBBefore {
		t.Fatalf("old watcher A event advanced B epoch from %+v to %+v", epochBBefore, got)
	}
	mu.Lock()
	bad := append([]Event(nil), misattributed...)
	mu.Unlock()
	if len(bad) != 0 {
		t.Fatalf("old watcher A event was delivered under retargeted alias/B: %+v", bad)
	}

	// Re-Ensure on the retargeted alias must retire wA and bind B.
	reg.Ensure(t.Context(), link)
	assertWatcherClosed(t, "old watcher A closed when retargeted alias re-ensured", wA)
	if reg.Coverage(dirA).Watching {
		t.Fatal("old target A remained watched after retargeted alias re-ensure")
	}
	if !reg.Coverage(dirB).Watching || !reg.Coverage(link).Watching {
		t.Fatalf("retargeted alias did not bind B: covB=%+v covLink=%+v",
			reg.Coverage(dirB), reg.Coverage(link))
	}

	reg.CloseRoot(link)
	if reg.Coverage(dirB).Watching {
		t.Fatal("closing retargeted alias did not close watcher B")
	}
	if spent := reg.spentForTest(); spent != 0 {
		t.Fatalf("descriptor budget leaked after close: spent=%d, want 0", spent)
	}
}

func TestAliasRetargetCloseBeforeReEnsureBindsNewTarget(t *testing.T) {
	base := t.TempDir()
	dirA := filepath.Join(base, "a")
	dirB := filepath.Join(base, "b")
	link := filepath.Join(base, "link")
	testutil.FailErr(t, "mkdir a", os.MkdirAll(dirA, 0o755))
	testutil.FailErr(t, "mkdir b", os.MkdirAll(dirB, 0o755))
	testutil.FailErr(t, "symlink link->a", os.Symlink(dirA, link))

	reg := newManualBudgetedRegistry(t, 4096)

	reg.Ensure(t.Context(), link)
	reg.mu.Lock()
	wA := reg.byDir[rootKey(dirA)]
	reg.mu.Unlock()
	if wA == nil {
		t.Fatal("watcher A not bound")
	}

	testutil.FailErr(t, "remove link->a", os.Remove(link))
	testutil.FailErr(t, "retarget link->b", os.Symlink(dirB, link))

	reg.CloseRoot(link)
	assertWatcherClosed(t, "watcher A closed before re-ensure", wA)
	if reg.Coverage(dirA).Watching {
		t.Fatal("target A remained watched after CloseRoot(link)")
	}

	reg.Ensure(t.Context(), link)
	if reg.Coverage(dirA).Watching {
		t.Fatal("target A unexpectedly watched after re-ensure on B")
	}
	if !reg.Coverage(dirB).Watching || !reg.Coverage(link).Watching {
		t.Fatalf("re-ensure did not bind B: covB=%+v covLink=%+v",
			reg.Coverage(dirB), reg.Coverage(link))
	}

	reg.CloseRoot(link)
	if spent := reg.spentForTest(); spent != 0 {
		t.Fatalf("descriptor budget leaked: spent=%d, want 0", spent)
	}
}

func newManualDebouncer() *debouncer {
	d := newDebouncer(DefaultDebounce)
	d.schedule = func(time.Duration, func()) *time.Timer { return nil }
	return d
}

func TestPendingDebouncedEventAndResyncTailCannotDeliverAsRetargetedAlias(t *testing.T) {
	t.Run("retarget_before_flush", func(t *testing.T) {
		base := t.TempDir()
		dirA := filepath.Join(base, "a")
		dirB := filepath.Join(base, "b")
		link := filepath.Join(base, "link")
		testutil.FailErr(t, "mkdir a", os.MkdirAll(dirA, 0o755))
		testutil.FailErr(t, "mkdir b", os.MkdirAll(dirB, 0o755))
		testutil.FailErr(t, "symlink link->a", os.Symlink(dirA, link))

		wantLink := absCleanForTest(t, link)
		wantB := absCleanForTest(t, dirB)
		wantPhysA := rootKey(dirA)

		d := newManualDebouncer()
		t.Cleanup(func() { d.flush(context.Background()) })

		var mu sync.Mutex
		var delivered []Event
		t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
			if ev.Kind != WorktreeChanged {
				return
			}
			if ev.ProjectDir == wantLink || ev.ProjectDir == wantB || ev.ProjectDir == wantPhysA {
				mu.Lock()
				delivered = append(delivered, ev)
				mu.Unlock()
			}
		}))

		// While link still points to A, delivery preserves the caller's link spelling.
		d.NotifyWorktreeChanges(t.Context(), link, []WorktreeChange{{Path: "valid.go", Kind: WorktreeChangeContent}}, SourceWatcher)
		d.flush(t.Context())
		mu.Lock()
		validEvents := append([]Event(nil), delivered...)
		delivered = nil
		mu.Unlock()
		if len(validEvents) != 1 || validEvents[0].ProjectDir != wantLink {
			t.Fatalf("while alias valid, delivered = %+v, want 1 event with ProjectDir %q", validEvents, wantLink)
		}

		// Queue a resync plus a post-resync tail on link while it points to A.
		epochABefore := CurrentEpoch(dirA)
		epochBBefore := CurrentEpoch(dirB)
		d.NotifyWorktreeChanges(t.Context(), link, []WorktreeChange{{Path: ".", Kind: WorktreeChangeResync}}, SourceWatcher)
		d.NotifyWorktreeChanges(t.Context(), link, []WorktreeChange{{Path: "after.go", Kind: WorktreeChangeStructural}}, SourceMutation)
		epochAAfterQueue := CurrentEpoch(dirA)

		// Retarget link to B BEFORE the pending burst flushes.
		testutil.FailErr(t, "remove link->a", os.Remove(link))
		testutil.FailErr(t, "retarget link->b", os.Symlink(dirB, link))

		d.flush(t.Context())

		if gotB := CurrentEpoch(dirB); gotB != epochBBefore {
			t.Fatalf("pending A burst advanced B epoch from %+v to %+v", epochBBefore, gotB)
		}
		mu.Lock()
		afterRetarget := append([]Event(nil), delivered...)
		mu.Unlock()
		if len(afterRetarget) != 2 {
			t.Fatalf("delivered %d events after retarget, want 2 (resync + tail): %+v", len(afterRetarget), afterRetarget)
		}
		for i, ev := range afterRetarget {
			if ev.ProjectDir != wantPhysA {
				t.Errorf("event[%d].ProjectDir = %q, want physical A %q (must not deliver as retargeted link/B)", i, ev.ProjectDir, wantPhysA)
			}
			if ev.EpochBootID != epochABefore.BootID || ev.WorktreeEpoch <= epochABefore.Value || ev.WorktreeEpoch > epochAAfterQueue.Value {
				t.Errorf("event[%d] epoch (%s:%d) outside A's range (%d, %d]", i, ev.EpochBootID, ev.WorktreeEpoch, epochABefore.Value, epochAAfterQueue.Value)
			}
		}
	})

	t.Run("observer_retargets_between_resync_and_tail", func(t *testing.T) {
		base := t.TempDir()
		dirA := filepath.Join(base, "a")
		dirB := filepath.Join(base, "b")
		link := filepath.Join(base, "link")
		testutil.FailErr(t, "mkdir a", os.MkdirAll(dirA, 0o755))
		testutil.FailErr(t, "mkdir b", os.MkdirAll(dirB, 0o755))
		testutil.FailErr(t, "symlink link->a", os.Symlink(dirA, link))

		wantLink := absCleanForTest(t, link)
		wantB := absCleanForTest(t, dirB)
		wantPhysA := rootKey(dirA)

		d := newManualDebouncer()
		t.Cleanup(func() { d.flush(context.Background()) })

		var mu sync.Mutex
		var delivered []Event
		var retargeted bool
		var retargetErr error
		t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
			if ev.Kind != WorktreeChanged {
				return
			}
			if ev.ProjectDir != wantLink && ev.ProjectDir != wantB && ev.ProjectDir != wantPhysA {
				return
			}
			mu.Lock()
			delivered = append(delivered, ev)
			shouldRetarget := !retargeted && slices.Contains(ev.Paths, ".")
			if shouldRetarget {
				retargeted = true
			}
			mu.Unlock()
			if shouldRetarget {
				if err := os.Remove(link); err != nil {
					retargetErr = err
				} else if err := os.Symlink(dirB, link); err != nil {
					retargetErr = err
				}
			}
		}))

		epochABefore := CurrentEpoch(dirA)
		epochBBefore := CurrentEpoch(dirB)
		d.NotifyWorktreeChanges(t.Context(), link, []WorktreeChange{{Path: ".", Kind: WorktreeChangeResync}}, SourceWatcher)
		d.NotifyWorktreeChanges(t.Context(), link, []WorktreeChange{{Path: "tail.go", Kind: WorktreeChangeStructural}}, SourceMutation)
		epochAAfterQueue := CurrentEpoch(dirA)

		d.flush(t.Context())

		testutil.FailErr(t, "retarget inside first observer callback", retargetErr)
		if gotB := CurrentEpoch(dirB); gotB != epochBBefore {
			t.Fatalf("observer-retargeted burst advanced B epoch from %+v to %+v", epochBBefore, gotB)
		}
		mu.Lock()
		got := append([]Event(nil), delivered...)
		mu.Unlock()
		if len(got) != 2 {
			t.Fatalf("delivered %d events, want 2 (resync then tail): %+v", len(got), got)
		}
		if got[0].ProjectDir != wantLink {
			t.Errorf("resync delivery ProjectDir = %q, want valid alias %q", got[0].ProjectDir, wantLink)
		}
		if got[1].ProjectDir != wantPhysA {
			t.Errorf("post-resync tail ProjectDir = %q, want physical A %q (revalidated after observer retarget)", got[1].ProjectDir, wantPhysA)
		}
		for i, ev := range got {
			if ev.EpochBootID != epochABefore.BootID || ev.WorktreeEpoch <= epochABefore.Value || ev.WorktreeEpoch > epochAAfterQueue.Value {
				t.Errorf("event[%d] epoch (%s:%d) outside A's range (%d, %d]", i, ev.EpochBootID, ev.WorktreeEpoch, epochABefore.Value, epochAAfterQueue.Value)
			}
		}
	})
}

func TestAliasRetargetPreservesIndependentPhysicalWatchOnOldTarget(t *testing.T) {
	for _, tc := range []struct {
		name       string
		aliasFirst bool
	}{
		{name: "direct_then_alias", aliasFirst: false},
		{name: "alias_then_direct", aliasFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			dirA := filepath.Join(base, "a")
			dirB := filepath.Join(base, "b")
			link := filepath.Join(base, "link")
			testutil.FailErr(t, "mkdir a", os.MkdirAll(dirA, 0o755))
			testutil.FailErr(t, "mkdir b", os.MkdirAll(dirB, 0o755))
			testutil.FailErr(t, "symlink link->a", os.Symlink(dirA, link))

			reg := newManualBudgetedRegistry(t, 4096)

			if tc.aliasFirst {
				reg.Ensure(t.Context(), link)
				reg.Ensure(t.Context(), dirA)
			} else {
				reg.Ensure(t.Context(), dirA)
				reg.Ensure(t.Context(), link)
			}
			reg.mu.Lock()
			wA := reg.byDir[rootKey(dirA)]
			countBefore := len(reg.byDir)
			reg.mu.Unlock()
			if wA == nil || countBefore != 1 {
				t.Fatalf("expected single shared watcher for A and link->A: wA=%p count=%d", wA, countBefore)
			}

			// Retarget alias to B and re-Ensure: A keeps its physical watch, B gets its own.
			testutil.FailErr(t, "remove link->a", os.Remove(link))
			testutil.FailErr(t, "retarget link->b", os.Symlink(dirB, link))
			reg.Ensure(t.Context(), link)

			reg.mu.Lock()
			gotA := reg.byDir[rootKey(dirA)]
			wB := reg.byDir[rootKey(dirB)]
			countAfter := len(reg.byDir)
			reg.mu.Unlock()
			if gotA != wA || wB == nil || wB == wA || countAfter != 2 {
				t.Fatalf("expected independent physical watches on A and B: gotA=%p wantA=%p wB=%p count=%d",
					gotA, wA, wB, countAfter)
			}
			if !reg.Coverage(dirA).Watching || !reg.Coverage(dirB).Watching || !reg.Coverage(link).Watching {
				t.Fatalf("expected active coverage on both A and B: covA=%+v covB=%+v covLink=%+v",
					reg.Coverage(dirA), reg.Coverage(dirB), reg.Coverage(link))
			}

			// Verify actual A event delivery after re-Ensure on both registration orders,
			// ensuring A's surviving watch delivers under A and never advances B.
			reg.debounce.flush(t.Context())
			wantA := absCleanForTest(t, dirA)
			if tc.aliasFirst {
				wantA = rootKey(dirA)
			}
			wantLink := absCleanForTest(t, link)
			wantB := absCleanForTest(t, dirB)
			epochBBefore := CurrentEpoch(dirB)
			var mu sync.Mutex
			var aEvents []Event
			var bEvents []Event
			t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
				if ev.Kind != WorktreeChanged || !slices.Contains(ev.Sources(), SourceWatcher) || !slices.Contains(ev.Paths, "from-a.go") {
					return
				}
				mu.Lock()
				switch ev.ProjectDir {
				case wantA:
					aEvents = append(aEvents, ev)
				case wantLink, wantB:
					bEvents = append(bEvents, ev)
				}
				mu.Unlock()
			}))
			gotA.handleWatcherEvent(t.Context(), fsnotify.Event{Name: filepath.Join(gotA.root, "from-a.go"), Op: fsnotify.Write})
			reg.debounce.flush(t.Context())
			if gotB := CurrentEpoch(dirB); gotB != epochBBefore {
				t.Fatalf("event on surviving watch A advanced B epoch from %+v to %+v", epochBBefore, gotB)
			}
			mu.Lock()
			gotAEvents := append([]Event(nil), aEvents...)
			gotBEvents := append([]Event(nil), bEvents...)
			mu.Unlock()
			if len(gotAEvents) != 1 || len(gotBEvents) != 0 {
				t.Fatalf("surviving watch A delivery = %d (want 1 under %q), misattributed to B/link = %d",
					len(gotAEvents), wantA, len(gotBEvents))
			}

			reg.CloseRoot(link)
			assertWatcherClosed(t, "watcher B closed via link", wB)
			if !reg.Coverage(dirA).Watching || reg.Coverage(dirB).Watching {
				t.Fatalf("closing link should retire B while keeping A live: covA=%+v covB=%+v",
					reg.Coverage(dirA), reg.Coverage(dirB))
			}

			reg.CloseRoot(dirA)
			assertWatcherClosed(t, "watcher A closed via dirA", wA)
			if spent := reg.spentForTest(); spent != 0 {
				t.Fatalf("descriptor budget leaked: spent=%d, want 0", spent)
			}
		})
	}
}

// When two projects share one watch (one via symlink, one directly) and the
// symlink is removed, health and rebind checks still follow the real folder so
// the remaining project recovers live changes after the folder disappears and
// returns, regardless of which name registered first.
func TestSharedWatchRebindsAfterFirstAliasRemovedAndFolderReturns(t *testing.T) {
	for _, order := range []string{"link_first", "direct_first"} {
		t.Run(order, func(t *testing.T) {
			base := t.TempDir()
			dir := filepath.Join(base, "real")
			away := filepath.Join(base, "away")
			link := filepath.Join(base, "link")
			testutil.FailErr(t, "mkdir real", os.MkdirAll(dir, 0o755))
			testutil.FailErr(t, "symlink link->real", os.Symlink(dir, link))

			reg := newManualBudgetedRegistry(t, 4096)
			if order == "link_first" {
				reg.Ensure(t.Context(), link)
				reg.Ensure(t.Context(), dir)
			} else {
				reg.Ensure(t.Context(), dir)
				reg.Ensure(t.Context(), link)
			}

			key := rootKey(dir)
			reg.mu.Lock()
			first := reg.byDir[key]
			reg.mu.Unlock()
			if first == nil {
				t.Fatal("shared watcher was not installed")
			}

			testutil.FailErr(t, "remove link", os.Remove(link))
			testutil.FailErr(t, "move folder away", os.Rename(dir, away))
			if first.verifyRootHealth() {
				t.Fatal("verifyRootHealth reported healthy while real folder was absent")
			}
			select {
			case <-first.done:
			case <-t.Context().Done():
				t.Fatal("faulted watcher did not close after real folder disappeared")
			}

			testutil.FailErr(t, "restore folder", os.Rename(away, dir))
			if !first.needsRebind() {
				t.Fatal("needsRebind = false after real folder returned with first alias removed")
			}

			reg.Ensure(t.Context(), dir)
			reg.mu.Lock()
			rebound := reg.byDir[key]
			reg.mu.Unlock()
			if rebound == nil || rebound == first {
				t.Fatalf("watcher did not rebind after folder returned: first=%p rebound=%p", first, rebound)
			}

			var mu sync.Mutex
			var delivered []Event
			t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
				if rootKey(ev.ProjectDir) != key || ev.Kind != WorktreeChanged || !slices.Contains(ev.Paths, "after-return.go") {
					return
				}
				mu.Lock()
				delivered = append(delivered, ev)
				mu.Unlock()
			}))

			rebound.handleWatcherEvent(t.Context(), fsnotify.Event{Name: filepath.Join(rebound.root, "after-return.go"), Op: fsnotify.Write})
			reg.debounce.flush(t.Context())
			mu.Lock()
			got := append([]Event(nil), delivered...)
			mu.Unlock()
			if len(got) != 1 {
				t.Fatalf("events after rebind = %+v, want 1 live change", got)
			}
		})
	}
}

// Real-filesystem tests (real folders, real OS watcher events, no synthetic
// handleWatcherEvent): when two projects share one watch (symlink and direct)
// and the symlink is either deleted or retargeted to another folder that has
// a same-named subfolder, a new subfolder and file in the original folder still
// deliver live changes for the original folder and never register the other
// folder's subfolder, in either registration order.
func TestSharedWatchSubfolderLiveEventsAfterAliasDeletedOrRetargeted(t *testing.T) {
	for _, scenario := range []string{"delete_link", "retarget_link"} {
		for _, order := range []string{"link_first", "direct_first"} {
			t.Run(scenario+"/"+order, func(t *testing.T) {
				base := t.TempDir()
				dirA := filepath.Join(base, "a")
				dirB := filepath.Join(base, "b")
				link := filepath.Join(base, "link")
				testutil.FailErr(t, "mkdir a", os.MkdirAll(dirA, 0o755))
				testutil.FailErr(t, "mkdir b/sub", os.MkdirAll(filepath.Join(dirB, "sub"), 0o755))
				testutil.FailErr(t, "symlink link->a", os.Symlink(dirA, link))

				reg := newBudgetedRegistry(4096)
				t.Cleanup(reg.CloseAll)

				if order == "link_first" {
					reg.Ensure(t.Context(), link)
					reg.Ensure(t.Context(), dirA)
				} else {
					reg.Ensure(t.Context(), dirA)
					reg.Ensure(t.Context(), link)
				}

				keyA := rootKey(dirA)
				keyB := rootKey(dirB)
				reg.mu.Lock()
				wA := reg.byDir[keyA]
				reg.mu.Unlock()
				if wA == nil {
					t.Fatal("shared watcher for A was not installed")
				}

				testutil.FailErr(t, "remove link", os.Remove(link))
				if scenario == "retarget_link" {
					testutil.FailErr(t, "retarget link->b", os.Symlink(dirB, link))
				}

				arrived := make(chan Event, 16)
				t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
					if ev.Kind != WorktreeChanged || !slices.Contains(ev.Sources(), SourceWatcher) {
						return
					}
					if rootKey(ev.ProjectDir) == keyA && slices.Contains(ev.Paths, "sub/live.go") {
						select {
						case arrived <- ev:
						default:
						}
					}
				}))

				subA := filepath.Join(dirA, "sub")
				testutil.FailErr(t, "mkdir a/sub", os.MkdirAll(subA, 0o755))
				testutil.WaitFor(t, "watch registers a/sub", func() bool {
					return wA.watchesDir(filepath.Join(keyA, "sub"))
				})
				testutil.FailErr(t, "write a/sub/live.go", os.WriteFile(filepath.Join(subA, "live.go"), []byte("package sub\n"), 0o644))

				select {
				case ev := <-arrived:
					if ev.ProjectDir != keyA {
						t.Fatalf("live event ProjectDir = %q, want physical A %q", ev.ProjectDir, keyA)
					}
				case <-t.Context().Done():
					t.Fatal("live change in a/sub/live.go never arrived")
				}

				if scenario == "retarget_link" && wA.watchesDir(filepath.Join(keyB, "sub")) {
					t.Fatalf("watcher for A registered B's subfolder %q", filepath.Join(keyB, "sub"))
				}
			})
		}
	}
}
