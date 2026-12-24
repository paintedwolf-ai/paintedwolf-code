package sourcefeed

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestProjectStopPreservesReboundRootWhileOldCallbackDrains(t *testing.T) {
	root, projectID := t.TempDir(), t.Name()
	roots := []RootSpec{{ID: "root", WorkspaceID: "workspace", Path: root}}
	t.Cleanup(func() { testutil.FailErr(t, "stop rebound project", StopProjectWatch(context.Background(), projectID)) })
	entered, release, completed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	block := sync.OnceFunc(func() { close(entered); <-release })
	EnsureProjectWatch(t.Context(), nil, projectID, "", roots, func(context.Context, string, ExternalBatch) { block() })
	watchRegMu.Lock()
	old := watchers[watchKey{projectID, ""}]
	watchRegMu.Unlock()
	go func() {
		defer close(completed)
		old.flushExternalChanges(t.Context(), pendingExternalBatch{resync: true})
	}()
	testutil.AwaitClosed(t, "old callback starts", entered)
	stopped := make(chan error, 1)
	go func() { stopped <- StopProjectWatch(t.Context(), projectID) }()
	testutil.WaitFor(t, "old routing is removed", func() bool {
		watchRegMu.Lock()
		defer watchRegMu.Unlock()
		return watchers[watchKey{projectID, ""}] == nil
	})
	changed, initial := make(chan struct{}, 1), make(chan struct{}, 1)
	EnsureProjectWatch(t.Context(), nil, projectID, "", roots, func(_ context.Context, _ string, batch ExternalBatch) {
		if batch.Resync {
			select {
			case initial <- struct{}{}:
			default:
			}
		}
		for _, change := range batch.Changes {
			if change.Path == "changed.txt" {
				select {
				case changed <- struct{}{}:
				default:
				}
			}
		}
	})
	testutil.WaitFor(t, "rebound root is covered", func() bool { return repochange.Coverage(root).Complete })
	testutil.Receive(t, "rebound startup resync is delivered", initial)
	unblock()
	testutil.AwaitClosed(t, "old callback completes", completed)
	testutil.FailErr(t, "old project stop completes", testutil.Receive(t, "old project stop", stopped))
	if !repochange.Coverage(root).Watching {
		t.Fatal("old project stop closed the rebound root stream")
	}
	testutil.FailErr(t, "write after old stop", os.WriteFile(filepath.Join(root, "changed.txt"), []byte("new binding\n"), 0o600))
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	select {
	case <-changed:
	case <-timer.C:
		t.Fatalf("rebound stream did not observe %q within 15s", "changed.txt")
	case <-t.Context().Done():
		t.Fatalf("test ended before rebound stream observed %q: %v", "changed.txt", t.Context().Err())
	}
}

// Replacing a project's roots publishes the previous binding's pending window
// once, as that project's resync, before the new binding takes over.
func TestProjectRootReplacementFlushesPendingResyncOnce(t *testing.T) {
	sink := &capturePub{}
	t.Cleanup(Bind(sink))
	projectID := t.Name()
	first := []RootSpec{{ID: "a", WorkspaceID: "workspace", Path: t.TempDir()}}
	replaced := []RootSpec{first[0], {ID: "b", WorkspaceID: "workspace", Path: t.TempDir()}}
	t.Cleanup(func() {
		testutil.FailErr(t, "stop replaced project", StopProjectWatch(context.Background(), projectID))
	})
	var reconciled atomic.Int32
	observer := func(_ context.Context, _ string, batch ExternalBatch) {
		if batch.Resync {
			reconciled.Add(1)
		}
	}
	if !EnsureProjectWatch(t.Context(), nil, projectID, "", first, observer) {
		t.Fatal("first binding was not new")
	}
	watchRegMu.Lock()
	previous := watchers[watchKey{projectID, ""}]
	watchRegMu.Unlock()
	// Hold the pending batch open without arming a real timer so only the
	// replacement drain can flush it.
	var scheduled atomic.Int32
	previous.changes.mu.Lock()
	previous.changes.afterFunc = func(_ time.Duration, _ func()) convergerTimer {
		scheduled.Add(1)
		return nil
	}
	previous.changes.mu.Unlock()
	previous.changes.queueResync(t.Context())
	if got := scheduled.Load(); got != 1 {
		t.Fatalf("pending window scheduled %d timers before replacement, want 1", got)
	}
	if !previous.changes.busy() {
		t.Fatal("pending window was not active before replacement")
	}
	if got := len(sink.batches()); got != 0 {
		t.Fatalf("pending window published %d batches before replacement", got)
	}
	if got := reconciled.Load(); got != 0 {
		t.Fatalf("pending window reconciled %d times before replacement", got)
	}
	if !EnsureProjectWatch(t.Context(), nil, projectID, "", replaced, observer) {
		t.Fatal("root replacement was not a new binding")
	}
	if previous.changes.busy() {
		t.Fatal("previous binding remained active after root replacement")
	}
	batches := sink.batches()
	if len(batches) != 1 {
		t.Fatalf("root replacement published %d batches, want 1: %+v", len(batches), batches)
	}
	if got := batches[0]; got.ProjectID != projectID || got.WorkspaceID != "workspace" || !got.Resync || len(got.Changes) != 0 {
		t.Fatalf("root replacement batch = %+v", got)
	}
	if got := reconciled.Load(); got != 1 {
		t.Fatalf("root replacement reconciled %d times, want 1", got)
	}
}
