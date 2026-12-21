package sourcefeed

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestProjectWatchStopReportsUndrainedCallbackAndSealsCopies(t *testing.T) {
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releaseHeld := func() { releaseOnce.Do(func() { close(release) }) }

	var held, stopped atomic.Bool
	var preStopCalls, postStopCalls atomic.Int64
	projectID := t.Name()
	t.Cleanup(func() {
		releaseHeld()
		_ = StopProjectWatch(context.Background(), projectID)
	})

	EnsureProjectWatch(t.Context(), nil, projectID, "", []RootSpec{{ID: "root", WorkspaceID: "workspace", Path: t.TempDir()}}, func(_ context.Context, _ string, _ ExternalBatch) {
		if stopped.Load() {
			postStopCalls.Add(1)
			return
		}
		preStopCalls.Add(1)
		if held.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
	})
	watchRegMu.Lock()
	watch := watchers[watchKey{projectID, ""}]
	watchRegMu.Unlock()

	go func() { defer close(done); watch.flushExternalChanges(t.Context(), pendingExternalBatch{resync: true}) }()
	testutil.AwaitClosed(t, "held callback entered", entered)

	// Replace the root binding while its old callback is still active.
	EnsureProjectWatch(t.Context(), nil, projectID, "", []RootSpec{{ID: "new-root", WorkspaceID: "workspace", Path: t.TempDir()}}, nil)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := StopProjectWatch(ctx, projectID); !errors.Is(err, context.Canceled) {
		t.Fatalf("stop with active callback = %v", err)
	}
	if err := StopProjectWatch(ctx, projectID); !errors.Is(err, context.Canceled) {
		t.Fatalf("retry lost active callback = %v", err)
	}
	releaseHeld()
	testutil.AwaitClosed(t, "held callback goroutine finished", done)
	testutil.FailErr(t, "drain released callback", StopProjectWatch(t.Context(), projectID))

	// A copied watch cannot invoke the callback again after routing is stopped.
	stopped.Store(true)
	beforeSealed := preStopCalls.Load()
	watch.flushExternalChanges(t.Context(), pendingExternalBatch{resync: true})
	if got := postStopCalls.Load(); got != 0 {
		t.Fatalf("copied watch delivered %d callback(s) after stop, want 0", got)
	}
	if got := preStopCalls.Load(); got != beforeSealed {
		t.Fatalf("pre-stop callback count changed after stop: got %d, want %d", got, beforeSealed)
	}
}

func TestProjectWatchReplacementFlushesPendingChangeWithoutBlockingOnHeldCallback(t *testing.T) {
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releaseHeld := func() { releaseOnce.Do(func() { close(release) }) }

	var held, stopped atomic.Bool
	var headMovedFlushes, postStopCalls atomic.Int64
	projectID := t.Name()
	t.Cleanup(func() {
		releaseHeld()
		_ = StopProjectWatch(context.Background(), projectID)
	})

	EnsureProjectWatch(t.Context(), nil, projectID, "", []RootSpec{{ID: "root", WorkspaceID: "workspace", Path: t.TempDir()}}, func(_ context.Context, _ string, batch ExternalBatch) {
		if stopped.Load() {
			postStopCalls.Add(1)
			return
		}
		if batch.HeadMoved {
			headMovedFlushes.Add(1)
			return
		}
		if held.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
	})
	watchRegMu.Lock()
	watch := watchers[watchKey{projectID, ""}]
	watchRegMu.Unlock()

	go func() { defer close(done); watch.flushExternalChanges(t.Context(), pendingExternalBatch{resync: true}) }()
	testutil.AwaitClosed(t, "held callback entered", entered)

	// Queue a pending change on the old converger before replacing the binding so
	// replacement synchronously flushes it through changeConverger.close while
	// the held callback is still active.
	watch.changes.queueHeadMoved(t.Context())
	EnsureProjectWatch(t.Context(), nil, projectID, "", []RootSpec{{ID: "new-root", WorkspaceID: "workspace", Path: t.TempDir()}}, nil)

	if got := headMovedFlushes.Load(); got != 1 {
		t.Fatalf("pending head-moved flushes during replacement = %d, want 1", got)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := StopProjectWatch(ctx, projectID); !errors.Is(err, context.Canceled) {
		t.Fatalf("stop with active callback after replacement = %v, want context.Canceled", err)
	}

	releaseHeld()
	testutil.AwaitClosed(t, "held callback goroutine finished", done)
	testutil.FailErr(t, "drain released callback", StopProjectWatch(t.Context(), projectID))

	stopped.Store(true)
	watch.flushExternalChanges(t.Context(), pendingExternalBatch{resync: true, headMoved: true})
	if got := postStopCalls.Load(); got != 0 {
		t.Fatalf("copied watch delivered %d callback(s) after stop, want 0", got)
	}
}
