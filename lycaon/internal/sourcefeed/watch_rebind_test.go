package sourcefeed

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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

func TestWatchLifetimeWaitDoesNotReturnEarlyAcrossReplacement(t *testing.T) {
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

	EnsureProjectWatch(t.Context(), lifetime, projectID, "", oldRoots, func(context.Context, string, ExternalBatch) {})
	watchRegMu.Lock()
	oldWatch := watchers[watchKey{projectID, ""}]
	watchRegMu.Unlock()

	oldWatch.changes.mu.Lock()
	oldWatch.changes.first = time.Now()
	oldWatch.changes.idle = make(chan struct{})
	oldWatch.changes.active = 1
	oldWatch.changes.headMoved = true
	oldWatch.changes.mu.Unlock()

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- lifetime.Wait(t.Context())
	}()

	// Ensure Wait has snapshotted oldWatch.changes and blocked in wait().
	buf := make([]byte, 1<<18)
	testutil.WaitFor(t, "Wait blocked on old converger", func() bool {
		n := runtime.Stack(buf, true)
		return strings.Contains(string(buf[:n]), "(*changeConverger).wait(")
	})

	delivered, release := make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseOnce)

	var busyDropped atomic.Bool
	stopPoll := make(chan struct{})
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		for {
			select {
			case <-stopPoll:
				return
			default:
				if !lifetime.Busy() {
					busyDropped.Store(true)
				}
			}
		}
	}()

	EnsureProjectWatch(t.Context(), lifetime, projectID, "", newRoots, func(_ context.Context, _ string, _ ExternalBatch) {
		close(delivered)
		<-release
	})

	select {
	case err := <-waitDone:
		close(stopPoll)
		<-pollDone
		t.Fatalf("Wait returned before replacement observer delivered moved batch (err=%v)", err)
	case <-delivered:
	case <-t.Context().Done():
		close(stopPoll)
		<-pollDone
		t.Fatalf("timed out waiting for replacement delivery: %v", t.Context().Err())
	}

	close(stopPoll)
	<-pollDone
	if busyDropped.Load() {
		t.Fatal("Busy transiently returned false across watch replacement handoff")
	}

	select {
	case err := <-waitDone:
		t.Fatalf("Wait returned while replacement observer was still running (err=%v)", err)
	default:
	}

	releaseOnce()
	testutil.FailErr(t, "Wait after release", <-waitDone)
}

func TestEnsureProjectWatchPreservesLateEventDuringReplacement(t *testing.T) {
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

	// Another project keeps both folders watched, and their opening resyncs end
	// first: a resync in the same window replaces the changes named beside it.
	openedA, openedB := make(chan struct{}), make(chan struct{})
	closeA, closeB := sync.OnceFunc(func() { close(openedA) }), sync.OnceFunc(func() { close(openedB) })
	t.Cleanup(repochange.RegisterDelivered(func(root string) {
		switch filepath.Clean(root) {
		case filepath.Clean(rootA):
			closeA()
		case filepath.Clean(rootB):
			closeB()
		}
	}))
	EnsureProjectWatch(t.Context(), lifetime, projectID+"-other", "", newRoots, func(context.Context, string, ExternalBatch) {})
	testutil.AwaitClosed(t, "first folder opened", openedA)
	testutil.AwaitClosed(t, "second folder opened", openedB)

	entered, release := make(chan struct{}), make(chan struct{})
	var blocked atomic.Bool
	var lateEpoch atomic.Uint64
	releaseOnce := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseOnce)
	unbindBlocker := repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if filepath.Clean(ev.ProjectDir) != filepath.Clean(rootA) || ev.Kind != repochange.WorktreeChanged {
			return
		}
		hasLate := false
		for _, ch := range ev.Changes {
			if filepath.Base(ch.Path) == "late.txt" {
				hasLate = true
				break
			}
		}
		if hasLate && blocked.CompareAndSwap(false, true) {
			lateEpoch.Store(ev.WorktreeEpoch)
			close(entered)
			<-release
		}
	})
	t.Cleanup(unbindBlocker)

	EnsureProjectWatch(t.Context(), lifetime, projectID, "", oldRoots, func(context.Context, string, ExternalBatch) {})
	// This observer comes after the project's own, so it sees the held event once
	// the project has taken or lost it.
	delivered := make(chan struct{})
	closeDelivered := sync.OnceFunc(func() { close(delivered) })
	t.Cleanup(repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if filepath.Clean(ev.ProjectDir) == filepath.Clean(rootA) && ev.WorktreeEpoch != 0 && ev.WorktreeEpoch == lateEpoch.Load() {
			closeDelivered()
		}
	}))

	testutil.FailErr(t, "write file in rootA", os.WriteFile(filepath.Join(rootA, "late.txt"), []byte("late\n"), 0o600))
	testutil.AwaitClosed(t, "earlier subscriber entered", entered)

	var mu sync.Mutex
	var late []Change
	EnsureProjectWatch(t.Context(), lifetime, projectID, "", newRoots, func(_ context.Context, _ string, batch ExternalBatch) {
		mu.Lock()
		defer mu.Unlock()
		for _, change := range batch.Changes {
			if change.Path == "late.txt" {
				late = append(late, change)
			}
		}
	})
	releaseOnce()
	testutil.AwaitClosed(t, "held event delivered", delivered)
	testutil.FailErr(t, "wait for the admitted changes", lifetime.Wait(t.Context()))

	mu.Lock()
	defer mu.Unlock()
	if len(late) == 0 {
		t.Fatal("the event held during the folder replacement was lost")
	}
	for _, change := range late {
		if change.RootID != "rA-new" {
			t.Fatalf("late event delivered with stale root IDs: %+v", late)
		}
	}
}

func TestEnsureProjectWatchRemapsAndTracksTakenBatch(t *testing.T) {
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
	testutil.FailErr(t, "write a.txt", os.WriteFile(filepath.Join(rootA, "a.txt"), []byte("v1\n"), 0o600))

	EnsureProjectWatch(t.Context(), lifetime, projectID, "", oldRoots, func(context.Context, string, ExternalBatch) {})
	watchRegMu.Lock()
	oldWatch := watchers[watchKey{projectID, ""}]
	watchRegMu.Unlock()

	// Simulate a batch already taken by fire() before publish() runs.
	oldWatch.changes.mu.Lock()
	oldWatch.changes.idle = make(chan struct{})
	oldWatch.changes.active = 1
	oldWatch.changes.mu.Unlock()
	taken := pendingExternalBatch{
		changes: []pendingExternalChange{{root: oldRoots[0], rel: "a.txt"}},
	}

	gotCh := make(chan ExternalBatch, 2)
	EnsureProjectWatch(t.Context(), lifetime, projectID, "", newRoots, func(_ context.Context, _ string, batch ExternalBatch) {
		gotCh <- batch
	})

	if !lifetime.Busy() {
		t.Fatal("lifetime Busy returned false while a taken batch was still unpublished")
	}

	go func() {
		defer oldWatch.changes.finish()
		oldWatch.changes.publish(t.Context(), taken)
	}()

	batch := testutil.Receive(t, "taken batch published to replacement observer", gotCh)
	if len(batch.Changes) != 1 || batch.Changes[0].RootID != "rA-new" || batch.Changes[0].Path != "a.txt" {
		t.Fatalf("taken batch published with wrong root/path: %+v, want rA-new/a.txt", batch.Changes)
	}
	testutil.FailErr(t, "wait lifetime", lifetime.Wait(t.Context()))
}
