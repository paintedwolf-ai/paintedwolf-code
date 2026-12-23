//go:build darwin && cgo

package repochange

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/fsnotify/fsevents"
	"github.com/fsnotify/fsnotify"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/resourceguard"
)

// FSEvents exists only on macOS; platform_watcher_fsnotify_test.go tests the
// Linux watcher.
func TestFSEventsWatcherIsRecursiveWithoutPerFileDescriptors(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "src", "generated")
	testutil.FailErr(t, "mkdir fixture", os.MkdirAll(nested, 0o755))
	for i := range 1000 {
		name := filepath.Join(nested, time.Unix(int64(i), 0).Format("150405.000000000"))
		testutil.FailErr(t, "write fixture", os.WriteFile(name, []byte("fixture"), 0o644))
	}
	before := resourceguard.DescriptorCount(t)
	w, err := newPlatformWatcher(root)
	testutil.FailErr(t, "new watcher", err)
	t.Cleanup(func() { _ = w.Close() })
	testutil.FailErr(t, "add root", w.Add(root))
	testutil.FailErr(t, "add nested", w.Add(nested))
	after := resourceguard.DescriptorCount(t)
	// O(1) descriptors for the recursive root stream (vs 1,000 files).
	if delta := after - before; delta > 32 {
		t.Fatalf("FSEvents opened %d descriptors for a 1,000-file tree", delta)
	}

	target := filepath.Join(nested, "fresh.go")
	testutil.FailErr(t, "write nested file", os.WriteFile(target, []byte("package fresh"), 0o644))
	wantWatcherEvent(t, w, target)
}

func TestFSEventsWatcherExtendsToExternalGitMetadata(t *testing.T) {
	root := t.TempDir()
	common := t.TempDir()
	refs := filepath.Join(common, "refs", "heads")
	testutil.FailErr(t, "mkdir refs", os.MkdirAll(refs, 0o755))
	testutil.FailErr(t, "seed external ref", os.WriteFile(filepath.Join(refs, "main"), []byte("cafebabe\n"), 0o644))
	w, err := newPlatformWatcher(root)
	testutil.FailErr(t, "new watcher", err)
	t.Cleanup(func() { _ = w.Close() })
	testutil.FailErr(t, "add root", w.Add(root))
	testutil.FailErr(t, "add external refs", w.Add(refs))

	// The ref is created after registration, so any event for it is a post-registration event.
	target := filepath.Join(refs, "topic")
	testutil.FailErr(t, "write external ref", os.WriteFile(target, []byte("deadbeef\n"), 0o644))
	wantWatcherEvent(t, w, target)
}

func TestFSEventsWatcherCloseDoesNotDependOnConsumerDrain(t *testing.T) {
	root := t.TempDir()
	w, err := newPlatformWatcher(root)
	testutil.FailErr(t, "new watcher", err)
	testutil.FailErr(t, "add root", w.Add(root))
	for i := range fseventsQueueLimit + 512 {
		name := filepath.Join(root, time.Unix(int64(i), 0).Format("150405.000000000"))
		testutil.FailErr(t, "write burst", os.WriteFile(name, []byte("x"), 0o644))
	}
	stream := w.(*fseventsPlatformWatcher)
	testutil.WaitFor(t, "the burst waits behind the undrained consumer", func() bool {
		stream.mu.Lock()
		defer stream.mu.Unlock()
		return len(stream.queue) > 0 || stream.collapsed
	})
	closed := make(chan struct{})
	go func() {
		_ = w.Close()
		close(closed)
	}()
	testutil.AwaitClosed(t, "Close returns with the consumer undrained", closed)
}

func TestFSEventsWatcherResyncBeforeTargetEventDoesNotBlock(t *testing.T) {
	root := t.TempDir()
	resolved, err := resolveWatchPath(root)
	testutil.FailErr(t, "resolve root", err)

	w := &fseventsPlatformWatcher{
		root:    root,
		events:  make(chan fsnotify.Event),
		resync:  make(chan struct{}),
		errors:  make(chan error, 1),
		done:    make(chan struct{}),
		wake:    make(chan struct{}, 1),
		watched: make(map[string]struct{}),
		roots:   []fseventsWatchRoot{{logical: root, resolved: resolved}},
	}
	w.wg.Add(1)
	go w.deliver()
	t.Cleanup(func() { _ = w.Close() })

	target := filepath.Join(root, "after_resync.go")
	w.enqueue(fseventsDelivery{resync: true})
	w.enqueue(fseventsDelivery{event: fsnotify.Event{Name: target, Op: fsnotify.Create}})

	// Verify strict FIFO delivery order: resync arrives before the subsequent event,
	// and draining both channels delivers the target without blocking.
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case _, ok := <-w.ResyncChannel():
		if !ok {
			t.Fatal("resync channel closed unexpectedly")
		}
	case ev := <-w.EventChannel():
		t.Fatalf("event %+v overtook preceding resync", ev)
	case <-timer.C:
		t.Fatal("timed out waiting for resync delivery")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	wantWatcherEventCtx(t, ctx, w, target)

	// Enqueue a second resync followed by a distinct target and hand it directly
	// to wantWatcherEventCtx without pre-draining the resync, exercising the test
	// reader's own ResyncChannel drain path.
	target2 := filepath.Join(root, "after_second_resync.go")
	w.enqueue(fseventsDelivery{resync: true})
	w.enqueue(fseventsDelivery{event: fsnotify.Event{Name: target2, Op: fsnotify.Create}})
	wantWatcherEventCtx(t, ctx, w, target2)
}

func TestFSEventsResyncFlagsDeliverWholeTreeResyncThroughWatcher(t *testing.T) {
	root := t.TempDir()
	resolved, err := resolveWatchPath(root)
	testutil.FailErr(t, "resolve root", err)

	reg := newWatcherRegistry()
	t.Cleanup(reg.CloseAll)
	reg.Ensure(t.Context(), root)
	if status := reg.SettleStatus(t.Context(), root, 5*time.Second); status != SettleQuiet {
		t.Fatalf("initial settle = %v, want %v", status, SettleQuiet)
	}

	key, err := filepath.Abs(root)
	testutil.FailErr(t, "abs root", err)
	reg.mu.Lock()
	ww := reg.byDir[key]
	reg.mu.Unlock()
	if ww == nil {
		t.Fatal("watcher not registered for root")
	}
	fw, ok := ww.watcher.(*fseventsPlatformWatcher)
	if !ok {
		t.Fatalf("platform watcher type = %T, want *fseventsPlatformWatcher", ww.watcher)
	}
	fw.mu.Lock()
	streamEvents := fw.pumps[0].stream.Events
	fw.mu.Unlock()

	var (
		mu       sync.Mutex
		observed []Event
	)
	unbind := RegisterObserver(func(_ context.Context, ev Event) {
		if canonicalDir(ev.ProjectDir) != canonicalDir(root) || ev.Kind != WorktreeChanged {
			return
		}
		mu.Lock()
		observed = append(observed, ev)
		mu.Unlock()
	})
	defer unbind()

	cases := []struct {
		name string
		flag fsevents.EventFlags
	}{
		{name: "MustScanSubDirs", flag: fsevents.MustScanSubDirs},
		{name: "KernelDropped", flag: fsevents.KernelDropped},
		{name: "UserDropped", flag: fsevents.UserDropped},
		{name: "EventIDsWrapped", flag: fsevents.EventIDsWrapped},
		{name: "RootChanged", flag: fsevents.RootChanged},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			observed = observed[:0]
			mu.Unlock()

			streamEvents <- []fsevents.Event{{
				Path:  filepath.Join(resolved, "watched"),
				Flags: tc.flag,
			}}
			if status := reg.SettleStatus(t.Context(), root, 5*time.Second); status != SettleQuiet {
				t.Fatalf("settle after %s = %v, want %v", tc.name, status, SettleQuiet)
			}

			mu.Lock()
			got := slices.Clone(observed)
			mu.Unlock()
			if len(got) != 1 {
				t.Fatalf("observed %d WorktreeChanged events for %s, want 1: %+v", len(got), tc.name, got)
			}
			ev := got[0]
			if !slices.Equal(ev.Paths, []string{"."}) {
				t.Fatalf("paths for %s = %v, want [.]", tc.name, ev.Paths)
			}
			if len(ev.Changes) != 1 || ev.Changes[0] != (WorktreeChange{Path: ".", Kind: WorktreeChangeResync}) {
				t.Fatalf("changes for %s = %+v, want [{Path:. Kind:WorktreeChangeResync}]", tc.name, ev.Changes)
			}
			if !StructuralPaths(ev).Full {
				t.Fatalf("StructuralPaths(%s).Full = false, want true", tc.name)
			}
		})
	}
}

func wantWatcherEvent(t *testing.T, w PlatformWatcher, target string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	wantWatcherEventCtx(t, ctx, w, target)
}

func wantWatcherEventCtx(t *testing.T, ctx context.Context, w PlatformWatcher, target string) {
	t.Helper()
	testutil.FailErr(t, "await watcher event", awaitWatcherEvent(ctx, w, target))
}

func awaitWatcherEvent(ctx context.Context, w PlatformWatcher, target string) error {
	var seen []fsnotify.Event
	resyncs := 0
	for {
		select {
		case event, ok := <-w.EventChannel():
			if !ok {
				return fmt.Errorf("event channel closed before event for %q; resyncs=%d received=%+v", target, resyncs, seen)
			}
			if len(seen) < 64 {
				seen = append(seen, event)
			}
			if event.Name == target && event.Op&(fsnotify.Create|fsnotify.Write|fsnotify.Rename) != 0 {
				return nil
			}
		case _, ok := <-w.ResyncChannel():
			if !ok {
				return fmt.Errorf("resync channel closed before event for %q; resyncs=%d received=%+v", target, resyncs, seen)
			}
			resyncs++
		case <-ctx.Done():
			return fmt.Errorf("context ended before event for %q (%w); resyncs=%d received=%+v", target, ctx.Err(), resyncs, seen)
		}
	}
}
