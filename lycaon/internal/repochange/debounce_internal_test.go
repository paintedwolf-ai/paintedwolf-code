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
	wantDir := canonicalDir(dir)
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
	for i := range maxDebouncePaths + 1 {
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
	dir := t.TempDir()
	wantDir := canonicalDir(dir)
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

func TestDebouncerDoesNotCoverAnUnpublishedEpochBetweenChanges(t *testing.T) {
	dir := t.TempDir()
	wantDir := canonicalDir(dir)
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
	done := PublicationAfter(dir, prior)
	if done == nil {
		t.Fatal("accepted burst has no publication")
	}
	missed := Advance(dir)
	d.NotifyWorktree(t.Context(), dir, []string{"later.txt"}, SourceWatcher)
	d.FlushForTest(t.Context())
	mu.Lock()
	event := delivered
	mu.Unlock()
	if event.WorktreeEpoch != missed.Value+1 || event.ContiguousAfter(prior) {
		t.Fatalf("burst %+v claimed the unobserved generation %d", event, missed.Value)
	}
	select {
	case <-done:
	default:
		t.Fatal("the delivered burst did not settle its publication")
	}
}

func TestExpediteCoversClaimedInFlightDelivery(t *testing.T) {
	dir := t.TempDir()
	wantDir := canonicalDir(dir)
	d := newDebouncer(time.Hour)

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

	done := d.NotifyWorktreeChanges(t.Context(), dir, []WorktreeChange{{Path: "a.txt", Kind: WorktreeChangeContent}}, SourceMutation)
	if done == nil {
		t.Fatal("accepted burst has no completion channel")
	}
	key := physicalDir(dir)
	d.mu.Lock()
	ent := d.pending[key]
	if ent != nil && ent.timer != nil {
		ent.timer.Stop()
	}
	d.mu.Unlock()
	if ent == nil {
		t.Fatal("expected pending debounce entry")
	}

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

	waitSet := d.expedite(dir)
	if len(waitSet) != 1 || waitSet[0] != done {
		t.Fatalf("expedite wait set = %d channels (match=%t), want 1 matching claimed delivery", len(waitSet), len(waitSet) == 1 && waitSet[0] == done)
	}

	waiterStarted := make(chan struct{})
	waiterDone := make(chan struct{})
	go func() {
		close(waiterStarted)
		for _, ch := range waitSet {
			<-ch
		}
		close(waiterDone)
	}()
	testutil.AwaitClosed(t, "waiter started", waiterStarted)

	releaseDelivery()
	testutil.AwaitClosed(t, "waiter observed completion", waiterDone)
	if !recorded.Load() {
		t.Fatal("observer callback had not recorded event when expedite completion settled")
	}
}
