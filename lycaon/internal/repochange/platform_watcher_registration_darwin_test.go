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

	t.Run("capacity exhaustion refuses before starting stream", func(t *testing.T) {
		var held []*descriptors.Lease
		defer func() {
			for _, l := range held {
				l.Release()
			}
		}()
		for {
			l, ok := controller.TryAcquire(descriptors.Watch, 4)
			if !ok {
				break
			}
			held = append(held, l)
		}
		if len(held) == 0 {
			t.Fatal("watch controller had no capacity to drain")
		}
		startCalls := 0
		stream, lease, err := admitFSEventStream([]string{"/project"}, func(*fsevents.EventStream) error {
			startCalls++
			return nil
		})
		if !errors.Is(err, descriptors.ErrCapacity) || stream != nil || lease != nil {
			t.Fatalf("admit under saturation = (stream=%v, lease=%v, err=%v), want ErrCapacity", stream, lease, err)
		}
		if startCalls != 0 {
			t.Fatalf("start callback invoked %d times under exhausted admission, want 0", startCalls)
		}
	})

	t.Run("start failure releases admitted lease", func(t *testing.T) {
		before := controller.Snapshot().ByClass[descriptors.Watch]
		want := errors.New("start refused")
		stream, lease, err := admitFSEventStream([]string{"/project"}, func(*fsevents.EventStream) error {
			return want
		})
		if !errors.Is(err, want) || stream != nil || lease != nil {
			t.Fatalf("admit with start error = (stream=%v, lease=%v, err=%v), want %v", stream, lease, err, want)
		}
		if after := controller.Snapshot().ByClass[descriptors.Watch]; after != before {
			t.Fatalf("watch descriptor usage after start failure = %d, want %d", after, before)
		}
	})

	t.Run("watcher close releases admitted lease", func(t *testing.T) {
		before := controller.Snapshot().ByClass[descriptors.Watch]
		stream, lease, err := admitFSEventStream([]string{"/project"}, func(*fsevents.EventStream) error {
			return nil
		})
		testutil.FailErr(t, "admit stream", err)
		if stream == nil || lease == nil {
			t.Fatalf("admit stream returned nil handle (stream=%v, lease=%v)", stream, lease)
		}
		if during := controller.Snapshot().ByClass[descriptors.Watch]; during <= before {
			t.Fatalf("watch descriptor usage during active admission = %d, want > %d", during, before)
		}
		w := &fseventsPlatformWatcher{
			root:         "/project",
			events:       make(chan fsnotify.Event),
			resync:       make(chan struct{}),
			errors:       make(chan error, 1),
			done:         make(chan struct{}),
			wake:         make(chan struct{}, 1),
			watched:      make(map[string]struct{}),
			streamLeases: []*descriptors.Lease{lease},
		}
		w.wg.Add(1)
		go w.deliver()
		testutil.FailErr(t, "close watcher", w.Close())
		if after := controller.Snapshot().ByClass[descriptors.Watch]; after != before {
			t.Fatalf("watch descriptor usage after Close = %d, want %d", after, before)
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
