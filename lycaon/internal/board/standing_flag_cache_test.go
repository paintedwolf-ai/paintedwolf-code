package board

import (
	"context"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/standingpatterns"
	"github.com/lycaon/lycaon/internal/testutil"
)

func countingFlagCache(t *testing.T) (*standingFlagCache, *atomic.Int32) {
	t.Helper()
	var loads atomic.Int32
	cache := newStandingFlagCache(func(_ context.Context, _ string, rules []standingpatterns.Pattern) []standingpatterns.FlagCount {
		n := loads.Add(1)
		return []standingpatterns.FlagCount{{Label: rules[0].Label, Count: int(n)}}
	})
	t.Cleanup(func() { testutil.FailErr(t, "drain standing flags", cache.drain(context.Background())) })
	return cache, &loads
}

// settle waits for the loads already started to publish.
func (c *standingFlagCache) settle() { c.warms.Wait() }

func TestStandingFlagCacheKeysByEpochAndRules(t *testing.T) {
	repochangetest.Acquire(t)
	dir := t.TempDir()
	repochangetest.Watch(t, dir)
	cache, loads := countingFlagCache(t)
	rules := []standingpatterns.Pattern{{ID: "one", Label: "First", Pattern: "x"}}

	if got := cache.peekOrWarm(t.Context(), dir, rules); len(got) != 0 {
		t.Fatalf("cold read = %+v, want explicit absence", got)
	}
	cache.settle()
	for range 5 {
		if got := cache.peekOrWarm(t.Context(), dir, rules); len(got) != 1 || got[0].Label != "First" {
			t.Fatalf("warm read = %+v, want First", got)
		}
	}
	if got := loads.Load(); got != 1 {
		t.Fatalf("loads = %d, want 1 for a stable epoch", got)
	}

	repochangetest.Touch(t, dir)
	if got := cache.peekOrWarm(t.Context(), dir, rules); len(got) != 0 {
		t.Fatalf("read after a change = %+v, want absence until revalidated", got)
	}
	cache.settle()
	if got := loads.Load(); got != 2 {
		t.Fatalf("loads = %d, want epoch invalidation", got)
	}

	changed := []standingpatterns.Pattern{{ID: "one", Label: "Changed", Pattern: "x"}}
	cache.peekOrWarm(t.Context(), dir, changed)
	cache.settle()
	if got := cache.peekOrWarm(t.Context(), dir, changed); len(got) != 1 || got[0].Label != "Changed" || loads.Load() != 3 {
		t.Fatalf("changed rules read = %+v after %d loads, want one reload", got, loads.Load())
	}
}

// Without complete coverage the last load is served, and repeated assemblies
// revalidate it once per coverage revalidation interval.
func TestStandingFlagCacheServesLastLoadUnderIncompleteCoverage(t *testing.T) {
	repochangetest.Acquire(t)
	dir := t.TempDir()
	cache, loads := countingFlagCache(t)
	now := time.Unix(1_000_000, 0)
	cache.now = func() time.Time { return now }
	rules := []standingpatterns.Pattern{{ID: "one", Label: "First", Pattern: "x"}}
	if repochange.Coverage(dir).Complete {
		t.Fatal("unwatched fixture reports complete coverage")
	}

	if got := cache.peekOrWarm(t.Context(), dir, rules); len(got) != 0 {
		t.Fatalf("cold read = %+v, want absence", got)
	}
	// Reads racing the first load see absence or that load, never another.
	for range 2 {
		if got := cache.peekOrWarm(t.Context(), dir, rules); len(got) > 1 || len(got) == 1 && got[0].Count != 1 {
			t.Fatalf("read during the first load = %+v, want absence or that load", got)
		}
	}
	cache.settle()
	for range 10 {
		repochangetest.Touch(t, dir)
		got := cache.peekOrWarm(t.Context(), dir, rules)
		if len(got) != 1 || got[0].Count != 1 {
			t.Fatalf("read under incomplete coverage = %+v, want the last load", got)
		}
	}
	cache.settle()
	if got := loads.Load(); got != 1 {
		t.Fatalf("loads = %d, want one load within the revalidation interval", got)
	}

	now = now.Add(repochange.CoverageRevalidationInterval)
	for range 3 {
		if got := cache.peekOrWarm(t.Context(), dir, rules); len(got) != 1 {
			t.Fatalf("read past the interval = %+v, want the last load while revalidating", got)
		}
	}
	cache.settle()
	if got := cache.peekOrWarm(t.Context(), dir, rules); len(got) != 1 || got[0].Count != 2 || loads.Load() != 2 {
		t.Fatalf("revalidated read = %+v after %d loads, want one revalidation", got, loads.Load())
	}
}

func TestStandingFlagCacheDrainCancelsAndJoinsLoads(t *testing.T) {
	entered := make(chan struct{})
	var returned atomic.Bool
	cache := newStandingFlagCache(func(ctx context.Context, _ string, _ []standingpatterns.Pattern) []standingpatterns.FlagCount {
		close(entered)
		<-ctx.Done()
		returned.Store(true)
		return nil
	})
	rules := []standingpatterns.Pattern{{ID: "one", Label: "First", Pattern: "x"}}
	dir := t.TempDir()
	cache.peekOrWarm(t.Context(), dir, rules)
	testutil.AwaitClosed(t, "standing flag load entered", entered)
	testutil.FailErr(t, "drain", cache.drain(t.Context()))
	if !returned.Load() {
		t.Fatal("drain returned before the running load")
	}
	cache.load = func(context.Context, string, []standingpatterns.Pattern) []standingpatterns.FlagCount {
		t.Error("drained cache started a load")
		return nil
	}
	if got := cache.peekOrWarm(t.Context(), dir, rules); len(got) != 0 {
		t.Fatalf("drained read = %+v", got)
	}
	cache.settle()
}

func TestStandingFlagCacheBoundsProjects(t *testing.T) {
	cache := newStandingFlagCache(func(context.Context, string, []standingpatterns.Pattern) []standingpatterns.FlagCount {
		return nil
	})
	for index := 0; index <= standingFlagProjectCap; index++ {
		cache.storeLocked(strconv.Itoa(index), standingFlagCacheRow{rulesHash: "rules"})
	}
	if len(cache.rows) != standingFlagProjectCap {
		t.Fatalf("rows = %d, want %d", len(cache.rows), standingFlagProjectCap)
	}
}

func TestStandingFlagCacheCanceledCallerDoesNotStartAnalysis(t *testing.T) {
	cache := newStandingFlagCache(func(context.Context, string, []standingpatterns.Pattern) []standingpatterns.FlagCount {
		t.Error("canceled caller started analysis")
		return nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if flags := cache.peekOrWarm(ctx, t.TempDir(), []standingpatterns.Pattern{{ID: "one", Pattern: "x"}}); len(flags) != 0 {
		t.Fatalf("canceled caller returned flags: %+v", flags)
	}
	cache.settle()
}
