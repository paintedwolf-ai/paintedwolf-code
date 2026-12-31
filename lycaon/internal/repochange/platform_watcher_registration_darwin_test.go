//go:build darwin && cgo

package repochange

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fsnotify/fsevents"
	"github.com/fsnotify/fsnotify"
	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestFSEventsRegistrationPreservesFullCallbackBuffer(t *testing.T) {
	const root = "/project"
	var queued int
	stream, err := startFSEventStream(root, func(stream *fsevents.EventStream) error {
		if len(stream.Paths) != 1 || stream.Paths[0] != root || stream.Resume || stream.EventID != 0 {
			t.Fatalf("unexpected live since-now registration config: paths=%v resume=%v eventID=%d", stream.Paths, stream.Resume, stream.EventID)
		}
		// Model callbacks arriving during Start, before the pump can run. No
		// native stream or elapsed-time threshold is needed for this invariant.
		queued = cap(stream.Events)
		for id := range queued {
			stream.Events <- []fsevents.Event{{Path: root + "/file", ID: uint64(id + 1), Flags: fsevents.ItemModified}}
		}
		return nil
	})
	testutil.FailErr(t, "register stream", err)
	if len(stream.Events) != queued {
		t.Fatalf("registration retained %d callback batches, want %d", len(stream.Events), queued)
	}
	for id := range queued {
		batch := <-stream.Events
		if len(batch) != 1 || batch[0].ID != uint64(id+1) || batch[0].Flags != fsevents.ItemModified {
			t.Fatalf("registration changed callback batch %d: %+v", id, batch)
		}
	}
}

func TestFSEventsRegistrationReturnsStartFailure(t *testing.T) {
	want := errors.New("native registration refused")
	stream, err := startFSEventStream("/project", func(*fsevents.EventStream) error { return want })
	if stream != nil || !errors.Is(err, want) {
		t.Fatalf("stream=%v error=%v, want registration failure", stream, err)
	}
}

func TestFSEventsAdmissionCapacityFailureAndCloseRelease(t *testing.T) {
	controller := descriptors.Process()
	watching := func() int { return controller.Snapshot().ByClass[descriptors.Watch] }

	t.Run("exhausted capacity refuses before the stream starts", func(t *testing.T) {
		var held []*descriptors.Lease
		defer func() {
			for _, lease := range held {
				lease.Release()
			}
		}()
		for {
			lease, ok := controller.TryAcquire(descriptors.Watch, 4)
			if !ok {
				break
			}
			held = append(held, lease)
		}
		if len(held) == 0 {
			t.Fatal("no watch capacity to use up")
		}
		started := false
		stream, lease, err := admitFSEventStream([]string{"/project"}, func(*fsevents.EventStream) error {
			started = true
			return nil
		})
		if !errors.Is(err, descriptors.ErrCapacity) || stream != nil || lease != nil || started {
			t.Fatalf("stream=%v lease=%v started=%v error=%v, want ErrCapacity before the start", stream, lease, started, err)
		}
	})

	t.Run("a failed start returns its capacity", func(t *testing.T) {
		before, refused := watching(), errors.New("start refused")
		during := before
		stream, lease, err := admitFSEventStream([]string{"/project"}, func(*fsevents.EventStream) error {
			during = watching()
			return refused
		})
		if !errors.Is(err, refused) || stream != nil || lease != nil {
			t.Fatalf("stream=%v lease=%v error=%v, want the start failure", stream, lease, err)
		}
		if after := watching(); during <= before || after != before {
			t.Fatalf("watch capacity in use: before=%d during=%d after=%d", before, during, after)
		}
	})

	t.Run("closing a watcher returns the capacity of every stream", func(t *testing.T) {
		before := watching()
		w, err := newPlatformWatcher(t.TempDir())
		testutil.FailErr(t, "new watcher", err)
		t.Cleanup(func() { _ = w.Close() })
		one := watching()
		testutil.FailErr(t, "add external root", w.Add(t.TempDir()))
		two := watching()
		testutil.FailErr(t, "close watcher", w.Close())
		if after := watching(); one <= before || two <= one || after != before {
			t.Fatalf("watch capacity in use: before=%d one stream=%d two streams=%d after close=%d", before, one, two, after)
		}
	})
}

func TestFSEventsExtendedRootEmitsRegistrationResyncAndDeliversLiveWrites(t *testing.T) {
	root := t.TempDir()
	external := t.TempDir()
	w, err := newPlatformWatcher(root)
	testutil.FailErr(t, "new watcher", err)
	t.Cleanup(func() { _ = w.Close() })
	testutil.FailErr(t, "add root", w.Add(root))
	testutil.FailErr(t, "add external root", w.Add(external))

	// Drain both EventChannel and ResyncChannel so earlier EventChannel traffic
	// cannot block the unbuffered deliver loop behind the registration resync.
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	gotResync := false
	for !gotResync {
		select {
		case _, ok := <-w.ResyncChannel():
			if !ok {
				t.Fatal("resync channel closed before extended-root registration resync")
			}
			gotResync = true
		case _, ok := <-w.EventChannel():
			if !ok {
				t.Fatal("event channel closed before extended-root registration resync")
			}
		case err, ok := <-w.ErrorChannel():
			if !ok {
				t.Fatal("error channel closed before extended-root registration resync")
			}
			t.Fatalf("watcher error before extended-root registration resync: %v", err)
		case <-ctx.Done():
			t.Fatalf("extended-root Add did not emit a registration-window resync: %v", ctx.Err())
		}
	}

	target := filepath.Join(external, "post_add.ref")
	testutil.FailErr(t, "write external file", os.WriteFile(target, []byte("def456\n"), 0o600))
	wantWatcherEventCtx(t, ctx, w, target)
}

type controlledChannelWatcher struct {
	events chan fsnotify.Event
	resync chan struct{}
	errors chan error
}

func (w *controlledChannelWatcher) Add(string) error                    { return nil }
func (w *controlledChannelWatcher) Remove(string) error                 { return nil }
func (w *controlledChannelWatcher) WatchList() []string                 { return nil }
func (w *controlledChannelWatcher) HasWatch(string) bool                { return true }
func (w *controlledChannelWatcher) EventChannel() <-chan fsnotify.Event { return w.events }
func (w *controlledChannelWatcher) ResyncChannel() <-chan struct{}      { return w.resync }
func (w *controlledChannelWatcher) ErrorChannel() <-chan error          { return w.errors }
func (w *controlledChannelWatcher) Close() error                        { return nil }

func TestFSEventsMissingTargetFailsBoundedEvenAfterResync(t *testing.T) {
	w := &controlledChannelWatcher{
		events: make(chan fsnotify.Event),
		resync: make(chan struct{}),
		errors: make(chan error),
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- awaitWatcherEvent(ctx, w, "/root/never_written.go")
	}()

	// Unbuffered sends prove awaitWatcherEvent consumed both signals without
	// returning early on resync or an unrelated path.
	sendBound := time.NewTimer(5 * time.Second)
	defer sendBound.Stop()
	select {
	case w.resync <- struct{}{}:
	case err := <-done:
		t.Fatalf("awaitWatcherEvent returned before resync: %v", err)
	case <-sendBound.C:
		t.Fatal("timed out sending resync to awaitWatcherEvent")
	}
	select {
	case w.events <- fsnotify.Event{Name: "/root/other.go", Op: fsnotify.Write}:
	case err := <-done:
		t.Fatalf("awaitWatcherEvent returned after resync alone: %v", err)
	case <-sendBound.C:
		t.Fatal("timed out sending unrelated event to awaitWatcherEvent")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("awaitWatcherEvent error = %v, want context.Canceled", err)
		}
	case <-sendBound.C:
		t.Fatal("awaitWatcherEvent did not return after context cancellation")
	}
}
