//go:build darwin && cgo

package repochange

import (
	"os"
	"path/filepath"
	"testing"
	"time"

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

func wantWatcherEvent(t *testing.T, w platformWatcher, target string) {
	t.Helper()
	var seen []fsnotify.Event
	resyncs := 0
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	for {
		select {
		case event, ok := <-w.EventChannel():
			if !ok {
				t.Fatalf("event channel closed before event for %q; resyncs=%d received=%+v", target, resyncs, seen)
			}
			if len(seen) < 64 {
				seen = append(seen, event)
			}
			if event.Name == target && event.Op&(fsnotify.Create|fsnotify.Write|fsnotify.Rename) != 0 {
				return
			}
		case _, ok := <-w.ResyncChannel():
			if !ok {
				t.Fatalf("resync channel closed before event for %q; resyncs=%d received=%+v", target, resyncs, seen)
			}
			resyncs++
		case <-timer.C:
			t.Fatalf("timed out after 30s waiting for event for %q; resyncs=%d received=%+v", target, resyncs, seen)
		case <-t.Context().Done():
			t.Fatalf("test context ended before event for %q; resyncs=%d received=%+v", target, resyncs, seen)
		}
	}
}
