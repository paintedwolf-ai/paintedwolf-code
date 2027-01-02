package git

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange"
)

func TestRepoSetCacheInvalidateDropsStaleInFlightAndStartsFreshFlight(t *testing.T) {
	t.Parallel()

	rootPath := t.TempDir()
	roots := []projectroot.RootRef{{ID: "r1", Path: rootPath, Label: "main", IsPrimary: true}}

	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	var initialized atomic.Bool

	cache := NewRepoSetCache(time.Minute)
	cache.probe = func(_ context.Context, path string) (string, bool, bool) {
		n := calls.Add(1)
		if n == 1 {
			close(started)
			<-release
			return "", false, true
		}
		if initialized.Load() {
			return path, true, true
		}
		return "", false, true
	}

	var wg sync.WaitGroup
	var staleResult []RepoRef
	wg.Add(1)
	go func() {
		defer wg.Done()
		staleResult = cache.GetOrLoad(t.Context(), "proj-1", 1, roots)
	}()

	<-started
	initialized.Store(true)
	cache.Invalidate("proj-1")

	// A post-invalidation caller must not join the pre-invalidation flight.
	fresh := cache.GetOrLoad(t.Context(), "proj-1", 1, roots)
	if len(fresh) != 1 || fresh[0].Toplevel != rootPath {
		t.Fatalf("post-invalidation GetOrLoad = %+v, want repo at %q", fresh, rootPath)
	}

	close(release)
	wg.Wait()
	if len(staleResult) != 1 || staleResult[0].Available || staleResult[0].Toplevel != "" {
		t.Fatalf("held pre-invalidation lookup returned %+v, want single unavailable entry", staleResult)
	}

	// After the held lookup finishes, neither entries nor toplevels may be overwritten with stale empty data.
	after := cache.GetOrLoad(t.Context(), "proj-1", 1, roots)
	if len(after) != 1 || after[0].Toplevel != rootPath {
		t.Fatalf("subsequent GetOrLoad after held lookup finished = %+v, want repo at %q", after, rootPath)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("probe calls = %d, want 2 (held pre-invalidation + fresh post-invalidation)", got)
	}
}

func TestRepoSetCacheRepochangeEventDuringHeldFirstLookupInvalidatesProject(t *testing.T) {
	rootPath := t.TempDir()
	roots := []projectroot.RootRef{{ID: "r1", Path: rootPath, Label: "main", IsPrimary: true}}

	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	var initialized atomic.Bool

	cache := NewRepoSetCache(time.Minute)
	cache.probe = func(_ context.Context, path string) (string, bool, bool) {
		n := calls.Add(1)
		if n == 1 {
			close(started)
			<-release
			return "", false, true
		}
		if initialized.Load() {
			return path, true, true
		}
		return "", false, true
	}
	releaseObserver := cache.RegisterRepochangeObserver()
	t.Cleanup(releaseObserver)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = cache.GetOrLoad(t.Context(), "proj-first", 1, roots)
	}()

	<-started
	initialized.Store(true)
	// Emit a structural .git change while the first lookup is still running (no settled toplevel yet).
	repochange.Notify(t.Context(), repochange.Event{
		ProjectDir: rootPath,
		Kind:       repochange.WorktreeChanged,
		Changes:    []repochange.WorktreeChange{{Path: ".git", Kind: repochange.WorktreeChangeStructural}},
		Source:     repochange.SourceWatcher,
	})

	// Post-event caller must start a fresh flight and see the newly initialized repo.
	fresh := cache.GetOrLoad(t.Context(), "proj-first", 1, roots)
	if len(fresh) != 1 || fresh[0].Toplevel != rootPath {
		t.Fatalf("post-event GetOrLoad = %+v, want repo at %q", fresh, rootPath)
	}

	close(release)
	wg.Wait()

	after := cache.GetOrLoad(t.Context(), "proj-first", 1, roots)
	if len(after) != 1 || after[0].Toplevel != rootPath {
		t.Fatalf("subsequent GetOrLoad after held first lookup = %+v, want repo at %q", after, rootPath)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("probe calls = %d, want 2 (held first lookup + fresh post-event lookup)", got)
	}
}
