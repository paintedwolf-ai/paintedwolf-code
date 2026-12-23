//go:build darwin && cgo

package repochange

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/fsnotify/fsevents"
	"github.com/fsnotify/fsnotify"
	"github.com/lycaon/lycaon/internal/testutil"
)

func newSentinelBatchWatcher() (*fseventsPlatformWatcher, chan struct{}) {
	barrier := make(chan struct{})
	return &fseventsPlatformWatcher{
		sentinelResolved: "/sentinel",
		sentinels:        map[string]chan struct{}{"token": barrier},
		done:             make(chan struct{}), wake: make(chan struct{}, 1),
		resync: make(chan struct{}, 4), events: make(chan fsnotify.Event, 4), errors: make(chan error),
	}, barrier
}

func TestFSEventsLossBeforeSentinelRelease(t *testing.T) {
	for name, flag := range map[string]fsevents.EventFlags{
		"must-scan": fsevents.MustScanSubDirs, "kernel-dropped": fsevents.KernelDropped,
		"user-dropped": fsevents.UserDropped, "wrapped": fsevents.EventIDsWrapped, "root-changed": fsevents.RootChanged,
	} {
		t.Run(name, func(t *testing.T) {
			for _, path := range []string{"/sentinel/token", "/sentinel/other", "/sentinel", "/workspace/file"} {
				w, barrier := newSentinelBatchWatcher()
				w.enqueueBatch([]fsevents.Event{{Path: path, Flags: flag | fsevents.ItemModified}})
				requireSentinelLossOrder(t, w, barrier)
			}
		})
	}
}

func requireSentinelLossOrder(t *testing.T, w *fseventsPlatformWatcher, barrier chan struct{}) {
	t.Helper()
	if first, ok := w.nextDelivery(); !ok || !first.resync || first.barrier != nil {
		t.Fatal("loss must trigger a repair before the flush barrier")
	}
	if second, ok := w.nextDelivery(); !ok || second.barrier != barrier {
		t.Fatal("expected the waiting barrier after one repair")
	}
	if _, ok := w.nextDelivery(); ok {
		t.Fatal("unexpected delivery after the barrier")
	}
}

func TestFSEventsOrdinarySentinelAndQueueCollapse(t *testing.T) {
	w, barrier := newSentinelBatchWatcher()
	w.enqueueBatch([]fsevents.Event{{Path: "/sentinel/other", Flags: fsevents.ItemCreated}})
	if _, ok := w.nextDelivery(); ok {
		t.Fatal("unmatched sentinel produced a delivery")
	}
	w.enqueueBatch([]fsevents.Event{{Path: "/sentinel/token", Flags: fsevents.ItemRemoved}})
	if next, ok := w.nextDelivery(); !ok || next.barrier != barrier {
		t.Fatal("ordinary sentinel did not release only its matching barrier")
	}
	if _, ok := w.nextDelivery(); ok {
		t.Fatal("ordinary sentinel leaked into the worktree")
	}
	w, barrier = newSentinelBatchWatcher()
	event := fsevents.Event{Path: "/workspace/file", Flags: fsevents.ItemModified}
	for range fseventsQueueLimit + 1 {
		w.enqueueBatch([]fsevents.Event{event})
	}
	w.enqueueBatch([]fsevents.Event{{Path: "/sentinel/token", Flags: fsevents.ItemCreated}})
	requireSentinelLossOrder(t, w, barrier)
	w.enqueueBatch([]fsevents.Event{event})
	if next, ok := w.nextDelivery(); !ok || next.event.Name != event.Path || next.event.Op != fsnotify.Write {
		t.Fatal("stream did not resume after queue collapse")
	}
}

func TestFSEventsMixedLossReachesWorktreeOnce(t *testing.T) {
	w, barrier := newSentinelBatchWatcher()
	defer w.Close()
	w.enqueueBatch([]fsevents.Event{
		{Path: "/sentinel/token", Flags: fsevents.UserDropped},
		{Path: "/workspace/file", Flags: fsevents.KernelDropped},
		{Path: "/workspace/other", Flags: fsevents.MustScanSubDirs},
	})
	w.wg.Add(1)
	go w.deliver()
	testutil.AwaitClosed(t, "mixed batch flush barrier", barrier)
	if len(w.resync) != 1 || len(w.events) != 0 {
		t.Fatal("mixed loss must reach the consumer once before the barrier")
	}
	root := canonicalDir(t.TempDir())
	var seen atomic.Int64
	t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
		if ev.ProjectDir == root && ev.Kind == WorktreeChanged && ev.Source == SourceWatcher && ev.ProducerCause == CauseWatcherResync && StructuralPaths(ev).Full {
			seen.Add(1)
		}
	}))
	downstream := &worktreeWatcher{root: root, watcher: w, refs: refObserver{root: root, physicalRoot: root}}
	downstream.drainPending(t.Context())
	if downstream.lossEpoch != 1 {
		t.Fatalf("expected one credential loss, got %d", downstream.lossEpoch)
	}
	if seen.Load() != 1 {
		t.Fatalf("expected one full watcher invalidation, got %d", seen.Load())
	}
}
