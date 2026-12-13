//go:build darwin && cgo

package repochange

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/fsnotify/fsevents"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestFSEventsNoSentinelAndMultiPumpReportSettleUnproven(t *testing.T) {
	ctx := t.Context()

	t.Run("cross-volume no sentinel", func(t *testing.T) {
		deny := func(string, string) bool { return false }
		previous := SentinelDeviceCheckForTest.Swap(&deny)
		t.Cleanup(func() { SentinelDeviceCheckForTest.Store(previous) })

		root := t.TempDir()
		r := newWatcherRegistry()
		t.Cleanup(r.CloseAll)

		r.Ensure(ctx, root)
		r.Seed(ctx, root, []WatchDirectory{{Path: root, EntryCount: 0}})
		testutil.WaitFor(t, "watcher coverage complete", func() bool { return r.Coverage(root).Complete })

		if got := r.SettleStatus(ctx, root, time.Second); got != SettleUnproven {
			t.Fatalf("SettleStatus without sentinel = %v, want SettleUnproven", got)
		}
	})

	t.Run("secondary stream pump", func(t *testing.T) {
		root := t.TempDir()
		secondary := t.TempDir()

		r := newWatcherRegistry()
		t.Cleanup(r.CloseAll)

		r.Ensure(ctx, root)
		r.Seed(ctx, root, []WatchDirectory{{Path: root, EntryCount: 0}})
		testutil.WaitFor(t, "watcher coverage complete", func() bool { return r.Coverage(root).Complete })

		key, err := filepath.Abs(root)
		testutil.FailErr(t, "abs root", err)
		r.mu.Lock()
		w := r.byDir[key]
		r.mu.Unlock()
		if w == nil {
			t.Fatalf("watcher missing for %s", key)
		}
		testutil.FailErr(t, "add secondary stream root", w.watcher.Add(secondary))

		if got := r.SettleStatus(ctx, root, time.Second); got != SettleUnproven {
			t.Fatalf("SettleStatus with secondary pump = %v, want SettleUnproven", got)
		}
	})
}

func TestFSEventsRemovalOnlySentinelDoesNotReleaseEarly(t *testing.T) {
	w := &fseventsPlatformWatcher{
		sentinelResolved: "/tmp/sentinel",
		sentinels:        map[string]chan struct{}{"s-1": make(chan struct{})},
		wake:             make(chan struct{}, 1),
	}
	w.enqueueBatch([]fsevents.Event{{
		Path:  "/tmp/sentinel/s-1",
		Flags: fsevents.ItemIsDir | fsevents.ItemRemoved,
	}})
	if d, ok := w.nextDelivery(); ok {
		t.Fatalf("removal-only sentinel released early: %+v", d)
	}
	w.enqueueBatch([]fsevents.Event{{
		Path:  "/tmp/sentinel/s-1",
		Flags: fsevents.ItemIsDir | fsevents.ItemCreated | fsevents.ItemRemoved,
	}})
	d, ok := w.nextDelivery()
	if !ok || d.barrier == nil {
		t.Fatalf("created+removed sentinel delivery = (%+v, %v), want barrier", d, ok)
	}
}

func TestFSEventsSentinelResyncEnqueuesResyncBeforeBarrier(t *testing.T) {
	w := &fseventsPlatformWatcher{
		sentinelResolved: "/tmp/sentinel",
		sentinels:        map[string]chan struct{}{"s-1": make(chan struct{})},
		wake:             make(chan struct{}, 1),
	}
	w.enqueueBatch([]fsevents.Event{{
		Path:  "/tmp/sentinel",
		Flags: fsevents.MustScanSubDirs,
	}})
	first, ok := w.nextDelivery()
	if !ok || !first.resync {
		t.Fatalf("first delivery = (%+v, %v), want resync before barrier", first, ok)
	}
	second, ok := w.nextDelivery()
	if !ok || second.barrier == nil {
		t.Fatalf("second delivery = (%+v, %v), want sentinel barrier after resync", second, ok)
	}
}
