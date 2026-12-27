//go:build darwin && cgo

package repochange

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/fsnotify/fsevents"
	"github.com/fsnotify/fsnotify"
	"github.com/lycaon/lycaon/internal/testutil"
)

func newBatchWatcher() *fseventsPlatformWatcher {
	return &fseventsPlatformWatcher{
		done: make(chan struct{}), wake: make(chan struct{}, 1),
		resync: make(chan struct{}, 4), events: make(chan fsnotify.Event, 4), errors: make(chan error),
	}
}

func TestFSEventsLossQueuesOneRepair(t *testing.T) {
	for name, flag := range map[string]fsevents.EventFlags{
		"must-scan": fsevents.MustScanSubDirs, "kernel-dropped": fsevents.KernelDropped,
		"user-dropped": fsevents.UserDropped, "wrapped": fsevents.EventIDsWrapped, "root-changed": fsevents.RootChanged,
		"mount": fsevents.Mount, "unmount": fsevents.Unmount,
	} {
		t.Run(name, func(t *testing.T) {
			unchanged, opening := unchangedSinceOpening(t)
			for _, path := range []string{"/private/elsewhere", "/workspace", "/workspace/file", unchanged} {
				w := newBatchWatcher()
				w.opening = opening
				w.enqueueBatch([]fsevents.Event{{Path: path, Flags: flag | fsevents.ItemModified}})
				requireSingleRepair(t, w)
			}
		})
	}
}

func requireSingleRepair(t *testing.T, w *fseventsPlatformWatcher) {
	t.Helper()
	if first, ok := w.nextDelivery(); !ok || !first.resync {
		t.Fatal("loss must queue a repair")
	}
	if _, ok := w.nextDelivery(); ok {
		t.Fatal("unexpected delivery after the repair")
	}
}

func TestFSEventsQueueCollapseRepairsOnceAndResumes(t *testing.T) {
	w := newBatchWatcher()
	event := fsevents.Event{Path: "/workspace/file", Flags: fsevents.ItemModified}
	for range fseventsQueueLimit + 1 {
		w.enqueueBatch([]fsevents.Event{event})
	}
	requireSingleRepair(t, w)
	w.enqueueBatch([]fsevents.Event{event})
	if next, ok := w.nextDelivery(); !ok || next.event.Name != event.Path || next.event.Op != fsnotify.Write {
		t.Fatal("stream did not resume after queue collapse")
	}
}

func TestFSEventsMixedLossReachesWorktreeOnce(t *testing.T) {
	w := newBatchWatcher()
	defer w.Close()
	w.enqueueBatch([]fsevents.Event{
		{Path: "/private/elsewhere", Flags: fsevents.UserDropped},
		{Path: "/workspace/file", Flags: fsevents.KernelDropped},
		{Path: "/workspace/other", Flags: fsevents.MustScanSubDirs},
	})
	w.wg.Add(1)
	go w.deliver()
	testutil.WaitFor(t, "mixed batch repair delivered", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return len(w.queue) == 0 && !w.collapsed && len(w.resync) > 0
	})
	if len(w.resync) != 1 || len(w.events) != 0 {
		t.Fatal("mixed loss must reach the consumer once")
	}
	root := canonicalDir(t.TempDir())
	var seen atomic.Int64
	t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
		if ev.ProjectDir == root && ev.Kind == WorktreeChanged && slices.Contains(ev.Sources(), SourceWatcher) && ev.ProducerCause == CauseWatcherResync && StructuralPaths(ev).Full {
			seen.Add(1)
		}
	}))
	downstream := &worktreeWatcher{root: root, watcher: w, refs: refObserver{root: root, physicalRoot: root}}
	downstream.drainPending(t.Context())
	if seen.Load() != 1 {
		t.Fatalf("expected one full watcher invalidation, got %d", seen.Load())
	}
}
