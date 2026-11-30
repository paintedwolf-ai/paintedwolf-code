package repochange

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
)

func TestDebouncerOverflowBecomesStructuralResync(t *testing.T) {
	t.Cleanup(func() { ResetDebouncerForTest(context.Background()) })
	var got Event
	t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) { got = ev }))
	d := newDebouncer(time.Hour)
	dir := t.TempDir()
	for i := range maxDebouncePaths + 1 {
		d.NotifyWorktreeChanges(context.Background(), dir, []WorktreeChange{{Path: fmt.Sprintf("p-%05d/file", i), Kind: WorktreeChangeContent}}, SourceWatcher)
	}
	d.FlushForTest(t.Context())
	if structural := StructuralPaths(got); !structural.Full {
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
	var delivered []string
	t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) { delivered = append(delivered, ev.ProjectDir) }))
	previous := processWatchers().debounce.currentDelay()
	dir := t.TempDir()

	restore := UseDebounce(t.Context(), time.Hour)
	if got := processWatchers().debounce.currentDelay(); got != time.Hour {
		t.Fatalf("delay = %v, want the hour set for the test", got)
	}
	NotifyWorktreeDebounced(t.Context(), dir, []string{"a.txt"}, SourceWatcher)
	if len(delivered) != 0 {
		t.Fatalf("a burst inside the window was delivered early: %v", delivered)
	}
	restore()
	if len(delivered) != 1 {
		t.Fatalf("restoring the window delivered %d bursts, want the one pending", len(delivered))
	}
	if got := processWatchers().debounce.currentDelay(); got != previous {
		t.Fatalf("restored delay = %v, want %v", got, previous)
	}
}

func TestDebouncerDoesNotCoverAnUnpublishedEpochBetweenChanges(t *testing.T) {
	dir := t.TempDir()
	prior := CurrentEpoch(dir)
	d := newDebouncer(time.Hour)
	var delivered Event
	t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) { delivered = ev }))

	d.NotifyWorktree(t.Context(), dir, []string{"first.txt"}, SourceWatcher)
	done := PublicationAfter(dir, prior)
	if done == nil {
		t.Fatal("accepted burst has no publication")
	}
	missed := Advance(dir)
	d.NotifyWorktree(t.Context(), dir, []string{"later.txt"}, SourceWatcher)
	d.FlushForTest(t.Context())
	if delivered.WorktreeEpoch != missed.Value+1 || delivered.ContiguousAfter(prior) {
		t.Fatalf("burst %+v claimed the unobserved generation %d", delivered, missed.Value)
	}
	select {
	case <-done:
	default:
		t.Fatal("the delivered burst did not settle its publication")
	}
}
