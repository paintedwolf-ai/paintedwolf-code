package repochange

import (
	"context"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDebouncerOverflowBecomesStructuralResync(t *testing.T) {
	t.Cleanup(func() { ResetDebouncerForTest(context.Background()) })
	dir := t.TempDir()
	wantDir := dir
	var mu sync.Mutex
	var got Event
	t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
		if ev.ProjectDir != wantDir {
			return
		}
		mu.Lock()
		got = ev
		mu.Unlock()
	}))
	d := newDebouncer(time.Hour)
	for i := range MaxDebouncePaths + 1 {
		d.NotifyWorktreeChanges(context.Background(), dir, []WorktreeChange{{Path: fmt.Sprintf("p-%05d/file", i), Kind: WorktreeChangeContent}}, SourceWatcher)
	}
	d.FlushForTest(t.Context())
	mu.Lock()
	event := got
	mu.Unlock()
	if structural := StructuralPaths(event); !structural.Full {
		t.Fatalf("overflow structural paths = %+v, want full resync", structural)
	}
}

func TestClassifyWatcherChangeUsesNativeEventKinds(t *testing.T) {
	for _, op := range []fsnotify.Op{fsnotify.Create, fsnotify.Remove, fsnotify.Rename, fsnotify.Chmod, fsnotify.Write | fsnotify.Create} {
		if got := classifyWatcherChange(op, false, nil); got != WorktreeChangeStructural {
			t.Fatalf("classifyWatcherChange(%v) = %v, want structural", op, got)
		}
	}
	if got := classifyWatcherChange(fsnotify.Write, false, nil); got != WorktreeChangeContent {
		t.Fatalf("classifyWatcherChange(write) = %v, want content", got)
	}
}

func TestClassifyWatcherWriteUsesStatFacts(t *testing.T) {
	if got := classifyWatcherChange(fsnotify.Write, true, nil); got != WorktreeChangeStructural {
		t.Fatalf("directory write = %v, want structural", got)
	}
	if got := classifyWatcherChange(fsnotify.Write, false, os.ErrNotExist); got != WorktreeChangeUnknown {
		t.Fatalf("missing write = %v, want unknown", got)
	}
}

func TestUseDebounceDeliversPendingBurstsAcrossTheSwap(t *testing.T) {
	holdWatcherLifetime(t)
	dir := t.TempDir()
	wantDir := dir
	var mu sync.Mutex
	var delivered []string
	t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
		if ev.ProjectDir != wantDir {
			return
		}
		mu.Lock()
		delivered = append(delivered, ev.ProjectDir)
		mu.Unlock()
	}))
	previous := processWatchers().debounce.currentDelay()

	restore := UseDebounce(t.Context(), time.Hour)
	if got := processWatchers().debounce.currentDelay(); got != time.Hour {
		t.Fatalf("delay = %v, want the hour set for the test", got)
	}
	NotifyWorktreeDebounced(t.Context(), dir, []string{"a.txt"}, SourceWatcher)
	mu.Lock()
	earlyCount := len(delivered)
	mu.Unlock()
	if earlyCount != 0 {
		t.Fatalf("a burst inside the window was delivered early: %d", earlyCount)
	}
	restore()
	mu.Lock()
	afterCount := len(delivered)
	mu.Unlock()
	if afterCount != 1 {
		t.Fatalf("restoring the window delivered %d bursts, want the one pending", afterCount)
	}
	if got := processWatchers().debounce.currentDelay(); got != previous {
		t.Fatalf("restored delay = %v, want %v", got, previous)
	}
}

func TestDebouncerDoesNotCoverAnInterleavedPublicationBetweenChanges(t *testing.T) {
	dir := t.TempDir()
	wantDir := dir
	prior := CurrentEpoch(dir)
	d := newDebouncer(time.Hour)
	var mu sync.Mutex
	var delivered Event
	t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
		if ev.ProjectDir != wantDir {
			return
		}
		mu.Lock()
		delivered = ev
		mu.Unlock()
	}))

	d.NotifyWorktree(t.Context(), dir, []string{"first.txt"}, SourceWatcher)
	done := PublicationAfterByKey(PhysicalKey(dir), prior)
	if done == nil {
		t.Fatal("accepted burst has no publication")
	}
	first := CurrentEpoch(dir)
	Notify(t.Context(), Event{ProjectDir: dir, Kind: WorktreeChanged, Paths: []string{"interleaved.txt"}})
	mu.Lock()
	interleaved := delivered.WorktreeEpoch
	mu.Unlock()
	if interleaved != first.Value+1 {
		t.Fatalf("interleaved epoch = %d, want %d", interleaved, first.Value+1)
	}
	d.NotifyWorktree(t.Context(), dir, []string{"later.txt"}, SourceWatcher)
	d.FlushForTest(t.Context())
	mu.Lock()
	event := delivered
	mu.Unlock()
	if event.WorktreeEpoch != interleaved+1 || event.ContiguousAfter(prior) {
		t.Fatalf("burst %+v claimed the interleaved generation %d", event, interleaved)
	}
	select {
	case <-done:
	default:
		t.Fatal("the delivered burst did not settle its publication")
	}
}

func TestCapturedEpochProbeDeclinesContentionAndInvalidation(t *testing.T) {
	root := t.TempDir()
	if _, ok := TryEpochSnapshot(EpochProbe{}); ok {
		t.Fatal("empty probe returned a generation")
	}
	epoch, probe := CaptureEpoch(root)
	sharedBus.epochs.mu.Lock()
	_, busy := TryEpochSnapshot(probe)
	sharedBus.epochs.mu.Unlock()
	if current, ok := TryEpochSnapshot(probe); busy || !ok || current != epoch {
		t.Fatalf("epoch probe must decline during publication and recover after release, busy=%v", busy)
	}
	sharedBus.epochs.advance(probe.physical)
	if current, ok := TryEpochSnapshot(probe); !ok || current == epoch {
		t.Fatal("probe retained a stale epoch")
	}
}

func TestPublicationAfterCoversClaimedInFlightDelivery(t *testing.T) {
	dir := t.TempDir()
	wantDir := absClean(dir)
	prior := CurrentEpoch(dir)
	d := newDebouncer(0)

	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	releaseDelivery := func() { releaseOnce.Do(func() { close(release) }) }
	var recorded atomic.Bool

	t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
		if ev.ProjectDir != wantDir {
			return
		}
		enterOnce.Do(func() {
			close(entered)
			<-release
		})
		recorded.Store(true)
	}))
	defer releaseDelivery()

	done := make(chan struct{})
	key := rootKey(dir)
	first := sharedBus.epochs.begin(key, done)
	ent := &debounceEntry{
		ctx:        t.Context(),
		root:       key,
		projectDir: wantDir,
		done:       done,
		changes:    map[reportedPath]WorktreeChangeKind{{path: "a.txt", source: SourceMutation}: WorktreeChangeContent},
		firstEpoch: first,
		epoch:      first,
	}
	d.mu.Lock()
	d.pending[key] = ent
	d.active[ent] = struct{}{}
	d.mu.Unlock()

	deliverDone := make(chan struct{})
	go func() {
		defer close(deliverDone)
		d.deliver(t.Context(), key, ent)
	}()
	defer func() {
		releaseDelivery()
		testutil.AwaitClosed(t, "in-flight delivery exits", deliverDone)
	}()
	testutil.AwaitClosed(t, "observer entered", entered)

	d.mu.Lock()
	pendingCount, activeCount := len(d.pending), len(d.active)
	d.mu.Unlock()
	if pendingCount != 0 || activeCount != 1 {
		t.Fatalf("claimed in-flight state: pending=%d active=%d, want pending=0 active=1", pendingCount, activeCount)
	}

	got := PublicationAfterByKey(key, prior)
	if got != done {
		t.Fatalf("PublicationAfterByKey returned %v, want claimed delivery completion channel %v", got, done)
	}

	waiterStarted := make(chan struct{})
	waiterDone := make(chan struct{})
	go func() {
		close(waiterStarted)
		<-got
		close(waiterDone)
	}()
	testutil.AwaitClosed(t, "waiter started", waiterStarted)

	releaseDelivery()
	testutil.AwaitClosed(t, "waiter observed completion", waiterDone)
	if !recorded.Load() {
		t.Fatal("observer callback had not recorded event when publication settled")
	}
}
