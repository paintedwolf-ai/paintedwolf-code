//go:build darwin && cgo

package repochange

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fsnotify/fsevents"
	"github.com/fsnotify/fsnotify"
	"github.com/lycaon/lycaon/internal/descriptors"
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

	awaitNewFileEvent(t, w, filepath.Join(nested, "fresh"))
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
	awaitNewFileEvent(t, w, filepath.Join(refs, "topic"))
}

func TestFSEventsWatcherCloseDoesNotDependOnConsumerDrain(t *testing.T) {
	root := t.TempDir()
	w, err := newPlatformWatcher(root)
	testutil.FailErr(t, "new watcher", err)
	testutil.FailErr(t, "add root", w.Add(root))
	// The burst enters where the native callback hands it over, so this does
	// not depend on when, or whether, macOS delivers it.
	stream := w.(*fseventsPlatformWatcher)
	burst := make([]fsevents.Event, fseventsQueueLimit/2)
	for i := range burst {
		burst[i] = fsevents.Event{Path: filepath.Join(stream.roots[0].resolved, fmt.Sprintf("burst-%d", i)), Flags: fsevents.ItemCreated}
	}
	stream.enqueueBatch(burst)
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
		events: make(chan fsnotify.Event),
		resync: make(chan struct{}),
		errors: make(chan error, 1),
		done:   make(chan struct{}),
		wake:   make(chan struct{}, 1),
		roots:  []fseventsWatchRoot{{logical: root, resolved: resolved}},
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

// awaitNewFileEvent creates files named after prefix until w reports one.
func awaitNewFileEvent(t *testing.T, w PlatformWatcher, prefix string) {
	t.Helper()
	var seen []fsnotify.Event
	resyncs := 0
	AwaitReport(t, "await watcher event", func(attempt int) {
		target := fmt.Sprintf("%s-%d", prefix, attempt)
		testutil.FailErr(t, "write "+target, os.WriteFile(target, []byte("new"), 0o644))
	}, func() bool {
		for {
			select {
			case event, ok := <-w.EventChannel():
				if !ok {
					t.Fatalf("event channel closed before event for %q; resyncs=%d received=%+v", prefix, resyncs, seen)
				}
				if len(seen) < 64 {
					seen = append(seen, event)
				}
				if strings.HasPrefix(event.Name, prefix+"-") && event.Op&(fsnotify.Create|fsnotify.Write|fsnotify.Rename) != 0 {
					return true
				}
			case _, ok := <-w.ResyncChannel():
				if !ok {
					t.Fatalf("resync channel closed before event for %q; resyncs=%d received=%+v", prefix, resyncs, seen)
				}
				resyncs++
			default:
				return false
			}
		}
	}, func() string { return fmt.Sprintf("resyncs=%d received=%+v", resyncs, seen) })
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

func TestExternalStreamsLastUntilTheirFinalRegistration(t *testing.T) {
	leases := func() int { return descriptors.Process().Snapshot().ByClass[descriptors.Watch] }
	before := leases()
	w, err := newPlatformWatcher(t.TempDir())
	testutil.FailErr(t, "open shared stream", err)
	t.Cleanup(func() { _ = w.Close() })
	shared := leases()
	for range 2 {
		dir := t.TempDir()
		alias := filepath.Join(t.TempDir(), "alias")
		testutil.FailErr(t, "link private directory", os.Symlink(dir, alias))
		testutil.FailErr(t, "register directory", w.Add(dir))
		private := leases()
		testutil.FailErr(t, "register alias", w.Add(alias))
		if private <= shared || leases() != private {
			t.Fatal("the directory and its alias should use one additional stream")
		}
		testutil.FailErr(t, "remove directory registration", w.Remove(dir))
		head := filepath.Join(alias, "HEAD")
		testutil.FailErr(t, "switch branches through alias", os.WriteFile(head, []byte("first"), 0o600))
		wantWatcherEventCtx(t, t.Context(), w, head)
		testutil.FailErr(t, "remove last registration", w.Remove(alias))
		if got := leases(); got != shared {
			t.Fatalf("watch leases before joining %d, after leaving %d", shared, got)
		}
	}
	dir := t.TempDir()
	testutil.FailErr(t, "register before shutdown", w.Add(dir))
	start := make(chan struct{})
	removed, closed := make(chan error, 1), make(chan error, 1)
	go func() { <-start; removed <- w.Remove(dir) }()
	go func() { <-start; closed <- w.Close() }()
	close(start)
	flusher := w.(flushingPlatformWatcher)
	if status := flusher.Flush(t.Context()); status != SettleUnproven && status != SettleUnsettled {
		t.Fatalf("unexpected barrier status during shutdown: %v", status)
	}
	testutil.FailErr(t, "remove during shutdown", testutil.Receive(t, "remove returns", removed))
	testutil.FailErr(t, "close shared stream", testutil.Receive(t, "close returns", closed))
	if w.HasWatch(dir) || flusher.Flush(t.Context()) != SettleUnsettled {
		t.Fatal("closed watcher retained a registration or accepted a flush")
	}
	if got := leases(); got != before {
		t.Fatalf("watch leases before opening %d, after closing %d", before, got)
	}
}
