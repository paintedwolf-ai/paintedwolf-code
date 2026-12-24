package repochange

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDebouncer_CoalescesWorktreeBurst(t *testing.T) {
	t.Cleanup(func() { ResetDebouncerForTest(context.Background()) }) // t.Context() is already canceled during cleanup

	var n atomic.Int32
	var lastPaths []string
	t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
		n.Add(1)
		lastPaths = append([]string(nil), ev.Paths...)
	}))

	dir := t.TempDir()
	d := newDebouncer(30 * time.Millisecond)
	d.NotifyWorktree(context.Background(), dir, []string{"a.go"}, SourceWatcher)
	d.NotifyWorktree(context.Background(), dir, []string{"b.go"}, SourceMutation)
	d.FlushForTest(t.Context())

	if n.Load() != 1 {
		t.Fatalf("expected 1 coalesced Notify, got %d", n.Load())
	}
	got := map[string]bool{}
	for _, p := range lastPaths {
		got[p] = true
	}
	if !got["a.go"] || !got["b.go"] {
		t.Fatalf("paths=%v", lastPaths)
	}
}

func TestNotifyWorktreeDebounced_EmitsWithSource(t *testing.T) {
	holdWatcherLifetime(t)
	t.Cleanup(func() { ResetDebouncerForTest(context.Background()) }) // t.Context() is already canceled during cleanup

	var got Event
	t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
		got = ev
	}))
	dir := t.TempDir()
	NotifyWorktreeDebounced(context.Background(), dir, []string{"x"}, SourceMutation)
	ResetDebouncerForTest(t.Context()) // flush

	if got.Kind != WorktreeChanged {
		t.Fatalf("kind=%v", got.Kind)
	}
	if !slices.Contains(got.Sources(), SourceMutation) {
		t.Fatalf("sources=%q", got.Sources())
	}
	abs, err := filepath.Abs(dir)
	testutil.FailErr(t, "abs", err)
	if got.ProjectDir != abs {
		t.Fatalf("ProjectDir=%q want %q", got.ProjectDir, abs)
	}
}

// Flush callbacks may queue more work while the lock is released.
func TestFlushForTestDeliversWorkQueuedDuringTheFlush(t *testing.T) {
	holdWatcherLifetime(t)
	t.Cleanup(func() { ResetDebouncerForTest(context.Background()) })

	dir := t.TempDir()
	var seen []string
	var queued atomic.Bool
	t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
		seen = append(seen, ev.Paths...)
		// Stands in for the watcher goroutine landing an event mid-flush.
		if queued.CompareAndSwap(false, true) {
			NotifyWorktreeDebounced(
				context.Background(), dir, []string{"late.go"}, SourceWatcher)
		}
	}))

	NotifyWorktreeDebounced(
		context.Background(), dir, []string{"first.go"}, SourceWatcher)
	ResetDebouncerForTest(t.Context())

	got := map[string]bool{}
	for _, p := range seen {
		got[p] = true
	}
	if !got["first.go"] || !got["late.go"] {
		t.Fatalf("paths=%v want both first.go and late.go", seen)
	}
}

func TestDebouncerPreservesStructuredChangeKinds(t *testing.T) {
	t.Cleanup(func() { ResetDebouncerForTest(context.Background()) })

	dir := t.TempDir()
	wantDir, err := filepath.Abs(dir)
	testutil.FailErr(t, "abs", err)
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
	d := newDebouncer(30 * time.Millisecond)
	d.NotifyWorktreeChanges(context.Background(), dir, []WorktreeChange{{Path: "edit.go", Kind: WorktreeChangeContent}}, SourceWatcher)
	d.NotifyWorktreeChanges(context.Background(), dir, []WorktreeChange{{Path: "new.go", Kind: WorktreeChangeStructural}}, SourceWatcher)
	d.NotifyWorktreeChanges(context.Background(), dir, []WorktreeChange{{Path: "ambiguous.go", Kind: WorktreeChangeContent}}, SourceWatcher)
	d.NotifyWorktree(context.Background(), dir, []string{"ambiguous.go"}, SourceWatcher)
	d.FlushForTest(t.Context())

	mu.Lock()
	event := got
	mu.Unlock()
	structural := StructuralPaths(event)
	if structural.Full {
		t.Fatal("coalesced paths requested full structural resync")
	}
	want := map[string]bool{"new.go": true, "ambiguous.go": true}
	for _, path := range structural.Paths {
		delete(want, path)
	}
	if len(want) != 0 {
		t.Fatalf("structural paths = %v, missing %v", structural.Paths, want)
	}
}

func TestStructuralPathsDistinguishesContentOnlyFromResync(t *testing.T) {
	content := Event{Kind: WorktreeChanged, Changes: []WorktreeChange{{Path: "file.go", Kind: WorktreeChangeContent}}}
	if structural := StructuralPaths(content); structural.Full || len(structural.Paths) != 0 {
		t.Fatalf("content-only structural paths = %+v, want no structural work", structural)
	}
	resync := Event{Kind: WorktreeChanged, Changes: []WorktreeChange{{Path: ".", Kind: WorktreeChangeResync}}}
	if structural := StructuralPaths(resync); !structural.Full {
		t.Fatalf("resync structural paths = %+v, want full", structural)
	}
	unknown := Event{Kind: WorktreeChanged, Paths: []string{"file.go"}}
	if structural := StructuralPaths(unknown); structural.Full || len(structural.Paths) != 1 || structural.Paths[0] != "file.go" {
		t.Fatalf("unknown structural paths = %+v, want path-conservative", structural)
	}
}

// holdWatcherLifetime keeps the process registry and its debouncer open for the
// test, as an engine does, whatever an earlier test released.
func holdWatcherLifetime(t *testing.T) {
	t.Helper()
	release := AcquireWatcherLifetime()
	t.Cleanup(func() { testutil.FailErr(t, "release watcher lifetime", release(context.Background())) })
}

// Two sources can report into one burst, in either order. Each report keeps
// its own source, and only the watcher's are held to the private paths.
func TestOneBurstKeepsEachReportsOwnSource(t *testing.T) {
	watcher, tool := []Source{SourceWatcher}, []Source{SourceMutation}
	for _, tc := range []struct {
		name          string
		watcher, tool string
		resync        Source
		want          map[string][]Source
	}{
		{name: "different paths", watcher: "outside.go", tool: "tool.go", want: map[string][]Source{"outside.go": watcher, "tool.go": tool}},
		{name: "the tool writes a private path", watcher: "outside.go", tool: "staging/new", want: map[string][]Source{"outside.go": watcher, "staging/new": tool}},
		{name: "the watcher reports a private path", watcher: "staging/new", tool: "tool.go", want: map[string][]Source{"tool.go": tool}},
		{name: "both report one path", watcher: "same.go", tool: "same.go", want: map[string][]Source{"same.go": {SourceMutation, SourceWatcher}}},
		{name: "the tool's reports collapse", watcher: "outside.go", tool: "tool.go", resync: SourceMutation, want: map[string][]Source{".": watcher}},
		{name: "the watcher's reports collapse", watcher: "outside.go", tool: "tool.go", resync: SourceWatcher, want: map[string][]Source{".": watcher}},
	} {
		for _, watcherFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/watcher first %t", tc.name, watcherFirst), func(t *testing.T) {
				root := t.TempDir()
				t.Cleanup(HoldPrivateTree(filepath.Join(root, "staging")))
				got := map[string][]Source{}
				deliveries := 0
				t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
					if ev.ProjectDir != absClean(root) {
						return
					}
					deliveries++
					for _, change := range ev.Changes {
						got[change.Path] = append(got[change.Path], change.Source)
					}
				}))
				d := newDebouncer(time.Hour)
				report := func(source Source, path string) {
					d.NotifyWorktree(t.Context(), root, []string{path}, source)
				}
				if watcherFirst {
					report(SourceWatcher, tc.watcher)
					report(SourceMutation, tc.tool)
				} else {
					report(SourceMutation, tc.tool)
					report(SourceWatcher, tc.watcher)
				}
				if tc.resync != "" {
					d.NotifyWorktreeChanges(t.Context(), root, []WorktreeChange{{Path: ".", Kind: WorktreeChangeResync}}, tc.resync)
				}
				d.FlushForTest(t.Context())
				for _, sources := range got {
					slices.Sort(sources)
				}
				if deliveries != 1 || !maps.EqualFunc(got, tc.want, slices.Equal[[]Source]) {
					t.Fatalf("%d deliveries reported %v, want one with %v", deliveries, got, tc.want)
				}
			})
		}
	}
}
