package repochange

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Every kind of change whose event is lost without a report reaches observers
// by the next audit, and a tree with nothing lost announces nothing.
func TestAuditAnnouncesOnlyWhatTheStreamLost(t *testing.T) {
	root := canonicalDir(t.TempDir())
	at := func(rel string) string { return filepath.Join(root, filepath.FromSlash(rel)) }
	write := func(rel, body string) {
		t.Helper()
		testutil.FailErr(t, "make directory for "+rel, os.MkdirAll(filepath.Dir(at(rel)), 0o755))
		testutil.FailErr(t, "write "+rel, os.WriteFile(at(rel), []byte(body), 0o644))
	}
	for _, rel := range []string{"edited", "removed", "moved", "mode", "kept", "dir/child"} {
		write(rel, "before")
	}
	lost := []struct {
		change func()
		want   []string
	}{
		{func() { write("added", "new") }, []string{"added"}},
		{func() { write("edited", "after!") }, []string{"edited"}},
		{func() { testutil.FailErr(t, "remove", os.Remove(at("removed"))) }, []string{"removed"}},
		{func() { testutil.FailErr(t, "rename", os.Rename(at("moved"), at("dir/renamed"))) }, []string{"dir/renamed", "moved"}},
		{func() { testutil.FailErr(t, "chmod", os.Chmod(at("mode"), 0o600)) }, []string{"mode"}},
		{func() { write("tree/deep/file", "new") }, []string{"tree", "tree/deep", "tree/deep/file"}},
		{func() { testutil.FailErr(t, "remove tree", os.RemoveAll(at("tree"))) }, []string{"tree", "tree/deep", "tree/deep/file"}},
		{func() {}, nil},
	}
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var announced []string
		t.Cleanup(RegisterObserver(func(_ context.Context, event Event) {
			if event.ProjectDir == root {
				mu.Lock()
				announced = append(announced, event.Paths...)
				mu.Unlock()
			}
		}))
		afterInterval := func() []string {
			time.Sleep(CoverageRevalidationInterval + time.Minute)
			synctest.Wait()
			mu.Lock()
			defer mu.Unlock()
			got := announced
			announced = nil
			slices.Sort(got)
			return got
		}
		platform := &errorTestWatcher{events: make(chan fsnotify.Event), errors: make(chan error), resync: make(chan struct{})}
		w := &worktreeWatcher{root: root, watcher: platform, done: make(chan struct{}), watched: map[string]int{root: 1},
			recursive: true, refs: refObserver{root: root, physicalRoot: root}, scope: sourcescope.New(root, sourcescope.Options{}),
			debounce: newDebouncer(DefaultDebounce),
			audit:    &deliveryAudit{ticker: time.NewTicker(CoverageRevalidationInterval), requests: make(chan chan struct{})}}
		stopped := make(chan struct{})
		go func() { w.loop(t.Context(), nil); close(stopped) }()
		defer func() { w.audit.stop(); close(w.done); <-stopped }()

		write("before-first-audit", "new")
		if got := afterInterval(); !slices.Equal(got, []string{"."}) {
			t.Fatalf("the first audit announced %v, want a full reconciliation", got)
		}
		for _, step := range lost {
			step.change()
			if got := afterInterval(); !slices.Equal(got, step.want) {
				t.Fatalf("audit announced %v, want %v", got, step.want)
			}
		}

		write("delivered", "new")
		platform.events <- fsnotify.Event{Name: at("delivered"), Op: fsnotify.Create}
		if got := afterInterval(); !slices.Equal(got, []string{"delivered"}) {
			t.Fatalf("a delivered change was announced as %v, want it once", got)
		}
	})
}
