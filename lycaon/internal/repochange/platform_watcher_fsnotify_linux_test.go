//go:build linux

package repochange

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/fsnotify/fsnotify"
	"github.com/lycaon/lycaon/internal/testutil"
)

func requireQueuedRemove(t *testing.T, label string, w *fsnotifyPlatformWatcher, want string) {
	t.Helper()
	var seen []fsnotify.Event
	found := false
	for {
		select {
		case err := <-w.errors:
			t.Fatalf("%s received unexpected watcher error: %v", label, err)
		case ev := <-w.events:
			if ev.Name == want && ev.Op&fsnotify.Remove != 0 {
				found = true
			} else {
				seen = append(seen, ev)
			}
		default:
			if !found {
				t.Fatalf("%s missing Remove event for %q after ordered Flush (seen=%v)", label, want, seen)
			}
			return
		}
	}
}

func TestNestedParentAndChildWatchersBothReceiveChildRemoval(t *testing.T) {
	m := &fsnotifyMux{}
	parent := t.TempDir()
	child := filepath.Join(parent, "nested")
	testutil.FailErr(t, "mkdir child", os.MkdirAll(child, 0o755))

	parentOnly := subscribeForTest(t, m)
	childOnly := subscribeForTest(t, m)
	both := subscribeForTest(t, m)

	testutil.FailErr(t, "parentOnly add", parentOnly.Add(parent))
	testutil.FailErr(t, "childOnly add", childOnly.Add(child))
	testutil.FailErr(t, "both add parent", both.Add(parent))
	testutil.FailErr(t, "both add child", both.Add(child))

	testutil.FailErr(t, "remove child", os.Remove(child))

	if status := parentOnly.Flush(t.Context()); status != SettleQuiet {
		t.Fatalf("Flush after removing %q = %v, want SettleQuiet", child, status)
	}

	requireQueuedRemove(t, "parentOnly", parentOnly, child)
	requireQueuedRemove(t, "childOnly", childOnly, child)
	requireQueuedRemove(t, "both", both, child)
}
