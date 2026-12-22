//go:build darwin && cgo

package repochange

import (
	"path/filepath"
	"testing"

	"github.com/fsnotify/fsevents"
	"github.com/fsnotify/fsnotify"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestFSEventsStreamsReportSettleUnproven(t *testing.T) {
	ctx := t.Context()

	t.Run("primary stream", func(t *testing.T) {
		root := t.TempDir()
		r := newWatcherRegistry()
		t.Cleanup(r.CloseAll)

		r.Ensure(ctx, root)
		r.Seed(ctx, root, []WatchDirectory{{Path: root, EntryCount: 0}})
		testutil.WaitFor(t, "watcher coverage complete", func() bool { return r.Coverage(root).Complete })

		waitCtx, maxWait := settleTestBudget(t)
		if got := r.SettleStatus(waitCtx, root, maxWait); got != SettleUnproven {
			t.Fatalf("SettleStatus on Darwin primary stream = %v, want SettleUnproven", got)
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

		waitCtx, maxWait := settleTestBudget(t)
		if got := r.SettleStatus(waitCtx, root, maxWait); got != SettleUnproven {
			t.Fatalf("SettleStatus with secondary pump = %v, want SettleUnproven", got)
		}
	})
}

func TestFSEventsStreamResyncAndReorderedEvents(t *testing.T) {
	root := t.TempDir()
	resolved, err := resolveWatchPath(root)
	testutil.FailErr(t, "resolve root", err)

	w := &fseventsPlatformWatcher{
		root:  root,
		roots: []fseventsWatchRoot{{logical: root, resolved: resolved}},
		wake:  make(chan struct{}, 1),
	}

	// Reordered create/rename and removal-only events translate without loss
	// while Flush still refuses to claim an ordered barrier.
	w.enqueueBatch([]fsevents.Event{
		{Path: filepath.Join(resolved, "removed.go"), Flags: fsevents.ItemIsFile | fsevents.ItemRemoved},
		{Path: filepath.Join(resolved, "moved", "dst.go"), Flags: fsevents.ItemIsFile | fsevents.ItemRenamed},
		{Path: filepath.Join(resolved, "created.go"), Flags: fsevents.ItemIsFile | fsevents.ItemCreated},
	})
	if got := w.Flush(t.Context()); got != SettleUnproven {
		t.Fatalf("Flush after reordered batch = %v, want SettleUnproven", got)
	}

	want := []struct {
		name string
		op   fsnotify.Op
	}{
		{filepath.Join(root, "removed.go"), fsnotify.Remove},
		{filepath.Join(root, "moved", "dst.go"), fsnotify.Rename},
		{filepath.Join(root, "created.go"), fsnotify.Create},
	}
	for i, tc := range want {
		d, ok := w.nextDelivery()
		if !ok || d.resync || d.event.Name != tc.name || d.event.Op != tc.op {
			t.Fatalf("delivery %d = (%+v, %v), want (%q, %v)", i, d, ok, tc.name, tc.op)
		}
	}

	// Stream resync flags still enqueue a resync signal.
	for _, flag := range []fsevents.EventFlags{
		fsevents.MustScanSubDirs,
		fsevents.KernelDropped,
		fsevents.UserDropped,
		fsevents.EventIDsWrapped,
		fsevents.RootChanged,
	} {
		w.enqueueBatch([]fsevents.Event{{Path: resolved, Flags: flag}})
		d, ok := w.nextDelivery()
		if !ok || !d.resync {
			t.Fatalf("resync flag %v delivery = (%+v, %v), want resync", flag, d, ok)
		}
	}
}
