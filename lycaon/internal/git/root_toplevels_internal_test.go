package git

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange"
)

type countedProbe struct {
	calls   int
	settled bool
}

func (p *countedProbe) probe(_ context.Context, rootPath string) (string, bool, bool) {
	p.calls++
	return gitrepo.CanonicalDir(rootPath), true, p.settled
}

func probedCache(t *testing.T, probe *countedProbe) (*RepoSetCache, *time.Time) {
	t.Helper()
	clock := time.Unix(0, 0)
	c := NewRepoSetCache(time.Second, withToplevelProbe(probe.probe))
	c.now = func() time.Time { return clock }
	return c, &clock
}

func testRoots(t *testing.T, n int) []projectroot.RootRef {
	t.Helper()
	base := t.TempDir()
	roots := make([]projectroot.RootRef, n)
	for i := range roots {
		roots[i] = projectroot.RootRef{ID: fmt.Sprintf("root-%d", i), Path: filepath.Join(base, fmt.Sprintf("r%d", i)), IsPrimary: i == 0}
	}
	return roots
}

// Adding N roots, one root-set generation at a time, asks git once per root;
// regrouping after the set's TTL asks it nothing.
func TestRepoSetCacheProbesEachRootOnce(t *testing.T) {
	const n = 5
	probe := &countedProbe{settled: true}
	c, clock := probedCache(t, probe)
	roots := testRoots(t, n)
	for generation := 1; generation <= n; generation++ {
		c.GetOrLoad(context.Background(), "p", generation, roots[:generation])
	}
	if probe.calls != n {
		t.Fatalf("probes after adding %d roots = %d, want %d", n, probe.calls, n)
	}
	for range 3 {
		*clock = clock.Add(time.Minute)
		c.GetOrLoad(context.Background(), "p", n, roots)
	}
	if probe.calls != n {
		t.Fatalf("probes after refreshes = %d, want %d", probe.calls, n)
	}
}

// A structural change at a root's .git forgets that root only; the next load
// asks git for it once.
func TestRepoSetCacheReprobesRootOnGitEntryChange(t *testing.T) {
	probe := &countedProbe{settled: true}
	c, _ := probedCache(t, probe)
	release := c.RegisterRepochangeObserver()
	t.Cleanup(release)
	roots := testRoots(t, 3)
	c.GetOrLoad(context.Background(), "p", 1, roots)

	repochange.Notify(context.Background(), repochange.Event{
		ProjectDir: roots[1].Path,
		Kind:       repochange.WorktreeChanged,
		Changes:    []repochange.WorktreeChange{{Path: ".git", Kind: repochange.WorktreeChangeStructural}},
		Source:     repochange.SourceWatcher,
	})
	c.GetOrLoad(context.Background(), "p", 1, roots)
	c.GetOrLoad(context.Background(), "p", 1, roots)
	if probe.calls != 4 {
		t.Fatalf("probes after one root's .git change = %d, want 4", probe.calls)
	}
}

// Dropping a root from the set forgets it, so adding it back asks git again.
func TestRepoSetCacheForgetsDroppedRoots(t *testing.T) {
	probe := &countedProbe{settled: true}
	c, _ := probedCache(t, probe)
	roots := testRoots(t, 2)
	c.GetOrLoad(context.Background(), "p", 1, roots)
	c.GetOrLoad(context.Background(), "p", 2, roots[:1])
	c.GetOrLoad(context.Background(), "p", 3, roots)
	if probe.calls != 3 {
		t.Fatalf("probes after drop and re-add = %d, want 3", probe.calls)
	}
}

// An answer git could not settle is asked again on the next load.
func TestRepoSetCacheKeepsOnlySettledAnswers(t *testing.T) {
	probe := &countedProbe{settled: false}
	c, clock := probedCache(t, probe)
	roots := testRoots(t, 1)
	c.GetOrLoad(context.Background(), "p", 1, roots)
	*clock = clock.Add(time.Minute)
	c.GetOrLoad(context.Background(), "p", 1, roots)
	if probe.calls != 2 {
		t.Fatalf("probes for an unsettled root = %d, want 2", probe.calls)
	}
}

// Invalidating a project re-asks git for each of its roots, and only its own.
func TestRepoSetCacheInvalidateReprobesProjectRoots(t *testing.T) {
	const n = 3
	probe := &countedProbe{settled: true}
	c, _ := probedCache(t, probe)
	roots, other := testRoots(t, n), testRoots(t, 1)
	c.GetOrLoad(context.Background(), "p", 1, roots)
	c.GetOrLoad(context.Background(), "q", 1, other)
	c.Invalidate("p")
	c.GetOrLoad(context.Background(), "p", 1, roots)
	c.GetOrLoad(context.Background(), "q", 1, other)
	if want := 2*n + 1; probe.calls != want {
		t.Fatalf("probes after invalidating p = %d, want %d", probe.calls, want)
	}
}

func withToplevelProbe(probe toplevelProbe) RepoSetCacheOption {
	return func(c *RepoSetCache) { c.probe = probe }
}
