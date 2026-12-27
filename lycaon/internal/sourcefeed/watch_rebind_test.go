package sourcefeed

import (
	"context"
	"os"
	"path/filepath"
	"sync"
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

func TestEnsureProjectWatchTransfersFirstTimestampAndKeepsLifetimeBusy(t *testing.T) {
	lifetime := &WatchLifetime{}
	t.Cleanup(func() {
		lifetime.Stop(context.Background())
		_ = lifetime.Wait(context.Background())
	})
	rootA, rootB := t.TempDir(), t.TempDir()
	projectID := t.Name()
	oldRoots := []RootSpec{{ID: "rA", WorkspaceID: "ws", Path: rootA}}
	newRoots := []RootSpec{
		{ID: "rA-new", WorkspaceID: "ws", Path: rootA},
		{ID: "rB", WorkspaceID: "ws", Path: rootB},
	}

	var oldCalls, newCalls int
	var mu sync.Mutex
	var gotBatches []ExternalBatch
	EnsureProjectWatch(t.Context(), lifetime, projectID, "", oldRoots, func(_ context.Context, _ string, _ ExternalBatch) {
		mu.Lock()
		oldCalls++
		mu.Unlock()
	})
	watchRegMu.Lock()
	oldWatch := watchers[watchKey{projectID, ""}]
	watchRegMu.Unlock()

	earlier := time.Now().Add(-2 * time.Second)
	oldWatch.changes.mu.Lock()
	oldWatch.changes.first = earlier
	oldWatch.changes.idle = make(chan struct{})
	oldWatch.changes.active = 1
	oldWatch.changes.headMoved = true
	oldWatch.changes.mu.Unlock()
	epochBefore := lifetime.Epoch()

	if !EnsureProjectWatch(t.Context(), lifetime, projectID, "", newRoots, func(_ context.Context, _ string, batch ExternalBatch) {
		mu.Lock()
		newCalls++
		gotBatches = append(gotBatches, batch)
		mu.Unlock()
	}) {
		t.Fatal("root replacement did not report new binding")
	}

	if !lifetime.Busy() {
		t.Fatal("lifetime Busy dropped to false across pending batch transfer")
	}
	if lifetime.Epoch() <= epochBefore {
		t.Fatalf("lifetime Epoch did not advance on moved batch: before=%d after=%d", epochBefore, lifetime.Epoch())
	}

	watchRegMu.Lock()
	newWatch := watchers[watchKey{projectID, ""}]
	watchRegMu.Unlock()
	newWatch.changes.mu.Lock()
	transferredFirst := newWatch.changes.first
	newWatch.changes.mu.Unlock()
	if !transferredFirst.Equal(earlier) {
		t.Fatalf("transferred first timestamp = %v, want %v", transferredFirst, earlier)
	}

	testutil.FailErr(t, "wait for moved batch delivery", lifetime.Wait(t.Context()))
	mu.Lock()
	defer mu.Unlock()
	if oldCalls != 0 {
		t.Fatalf("old observer called %d times after replacement, want 0", oldCalls)
	}
	if newCalls != 1 || len(gotBatches) != 1 || !gotBatches[0].HeadMoved {
		t.Fatalf("new observer calls=%d batches=%+v, want 1 HeadMoved batch", newCalls, gotBatches)
	}
}
