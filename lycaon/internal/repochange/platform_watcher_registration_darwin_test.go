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

func TestFSEventsExtendedRootReconcilesRegistrationWindowAndDeliversLiveWrites(t *testing.T) {
	root := t.TempDir()
	external := t.TempDir()
	w, err := newPlatformWatcher(root)
	testutil.FailErr(t, "new watcher", err)
	t.Cleanup(func() { _ = w.Close() })
	testutil.FailErr(t, "add root", w.Add(root))

	// Write a pre-registration metadata change before extending the watcher.
	prePath := filepath.Join(external, "pre_registration.ref")
	testutil.FailErr(t, "write pre-registration ref", os.WriteFile(prePath, []byte("abc123\n"), 0o600))
	testutil.FailErr(t, "add external root", w.Add(external))

	// Drain both EventChannel and ResyncChannel so earlier EventChannel traffic
	// cannot block the unbuffered deliver loop behind a pending resync.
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
	// The registration resync prompts reconciliation of pre-Start metadata.
	gotPre, err := os.ReadFile(prePath)
	testutil.FailErr(t, "reconcile pre-registration ref", err)
	if string(gotPre) != "abc123\n" {
		t.Fatalf("reconciled ref = %q, want %q", string(gotPre), "abc123\n")
	}

	target := filepath.Join(external, "post_add.ref")
	testutil.FailErr(t, "write external file", os.WriteFile(target, []byte("def456\n"), 0o600))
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

	// Enqueue a resync followed by an unrelated event; once both have been
	// consumed by awaitWatcherEvent, cancel ctx and verify it fails rather than
	// succeeding on resync or cancellation.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- awaitWatcherEvent(ctx, w, filepath.Join(root, "never_written.go"))
	}()
	w.enqueue(fseventsDelivery{resync: true})
	w.enqueue(fseventsDelivery{event: fsnotify.Event{Name: filepath.Join(root, "other.go"), Op: fsnotify.Write}})
	testutil.WaitFor(t, "resync and unrelated event drained", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return len(w.queue) == 0
	})
	cancel()
	if err := testutil.Receive(t, "awaitWatcherEvent cancellation", done); !errors.Is(err, context.Canceled) {
		t.Fatalf("awaitWatcherEvent error = %v, want context.Canceled", err)
	}
}
