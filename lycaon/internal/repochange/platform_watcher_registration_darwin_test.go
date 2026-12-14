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

func TestFSEventsExtendedRootEmitsRegistrationResync(t *testing.T) {
	root := t.TempDir()
	external := t.TempDir()
	w, err := newPlatformWatcher(root)
	testutil.FailErr(t, "new watcher", err)
	t.Cleanup(func() { _ = w.Close() })
	testutil.FailErr(t, "add root", w.Add(root))
	testutil.FailErr(t, "add external root", w.Add(external))

	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case _, ok := <-w.ResyncChannel():
		if !ok {
			t.Fatal("resync channel closed before extended-root registration resync")
		}
	case <-timer.C:
		t.Fatal("extended-root Add did not emit a registration-window resync")
	}

	target := filepath.Join(external, "post_add.txt")
	testutil.FailErr(t, "write external file", os.WriteFile(target, []byte("ok\n"), 0o600))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	wantWatcherEventCtx(t, ctx, w, target)
}

func TestFSEventsMissingTargetFailsBoundedEvenAfterResync(t *testing.T) {
	root := t.TempDir()
	resolved, err := resolveWatchPath(root)
	testutil.FailErr(t, "resolve root", err)

	w := &fseventsPlatformWatcher{
		root:    root,
		events:  make(chan fsnotify.Event),
		resync:  make(chan struct{}),
		errors:  make(chan error, 1),
		done:    make(chan struct{}),
		wake:    make(chan struct{}, 1),
		watched: make(map[string]struct{}),
		roots:   []fseventsWatchRoot{{logical: root, resolved: resolved}},
	}
	w.wg.Add(1)
	go w.deliver()
	t.Cleanup(func() { _ = w.Close() })

	w.enqueue(fseventsDelivery{resync: true})
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	err = awaitWatcherEvent(ctx, w, filepath.Join(root, "never_written.go"))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("awaitWatcherEvent error = %v, want context.DeadlineExceeded", err)
	}
}
