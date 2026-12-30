//go:build darwin && cgo

package repochange

import (
	"testing"

	"github.com/fsnotify/fsevents"
	"github.com/fsnotify/fsnotify"
	"github.com/lycaon/lycaon/internal/testutil"
)

// DeliverNativeForTest gives root's stream one FSEvents report and returns when
// its watch has handled it.
func DeliverNativeForTest(t *testing.T, root string, report fsevents.Event) {
	t.Helper()
	r := processWatchers()
	r.mu.Lock()
	stream := r.byDir[root].watcher.(*fseventsPlatformWatcher)
	r.mu.Unlock()
	stream.enqueueBatch([]fsevents.Event{report})
	// The watch skips a write of its root. It takes the first marker after it
	// has handled the report, and the second leaves the queue after that.
	for range 2 {
		stream.enqueue(fseventsDelivery{event: fsnotify.Event{Name: root, Op: fsnotify.Write}})
	}
	testutil.WaitFor(t, "the watch handles the report", func() bool {
		stream.mu.Lock()
		defer stream.mu.Unlock()
		return len(stream.queue) == 0
	})
}
