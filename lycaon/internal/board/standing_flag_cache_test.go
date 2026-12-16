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

func awaitWarmLoad(t *testing.T, done <-chan struct{}, cache *standingFlagCache, dir string, rules []standingpatterns.Pattern) []standingpatterns.FlagCount {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("background standing flag warm did not run")
	}
	var result []standingpatterns.FlagCount
	testutil.WaitFor(t, "background standing flag warm published snapshot", func() bool {
		flags, ok := cache.lookup(dir, repochange.CurrentEpoch(dir), standingRulesHash(rules))
		if ok {
			result = flags
		}
		return ok
	})
	return result
}

func TestStandingFlagCacheKeysByEpochAndRules(t *testing.T) {
	repochangetest.Acquire(t)
	dir := t.TempDir()
	repochangetest.Watch(t, dir)
	var loads atomic.Int32
	loaded := make(chan struct{}, 8)
	cache := newStandingFlagCache(func(_ context.Context, _ string, rules []standingpatterns.Pattern) []standingpatterns.FlagCount {
		loads.Add(1)
		loaded <- struct{}{}
		return []standingpatterns.FlagCount{{Label: rules[0].Label, Count: 1}}
	})
	rules := []standingpatterns.Pattern{{ID: "one", Label: "First", Pattern: "x"}}

	if got := cache.peekOrWarm(t.Context(), dir, rules); len(got) != 0 {
		t.Fatalf("cold peekOrWarm returned %+v, want nil", got)
	}
	awaitWarmLoad(t, loaded, cache, dir, rules)
	if got := cache.peekOrWarm(t.Context(), dir, rules); len(got) != 1 || got[0].Label != "First" {
		t.Fatalf("warm peekOrWarm = %+v, want First", got)
	}
	if got := loads.Load(); got != 1 {
		t.Fatalf("loads = %d, want 1 for a stable epoch", got)
	}

	repochange.Advance(dir)
	cache.peekOrWarm(t.Context(), dir, rules)
	awaitWarmLoad(t, loaded, cache, dir, rules)
	if got := loads.Load(); got != 2 {
		t.Fatalf("loads = %d, want epoch invalidation", got)
	}

	changed := []standingpatterns.Pattern{{ID: "one", Label: "Changed", Pattern: "x"}}
	cache.peekOrWarm(t.Context(), dir, changed)
	awaitWarmLoad(t, loaded, cache, dir, changed)
	if got := loads.Load(); got != 3 {
		t.Fatalf("loads = %d, want rules invalidation", got)
	}
}

func TestStandingFlagCacheBypassesIncompleteWatchCoverage(t *testing.T) {
	repochangetest.Acquire(t)
	dir := t.TempDir()
	var loads atomic.Int32
	loaded := make(chan struct{}, 4)
	cache := newStandingFlagCache(func(_ context.Context, _ string, _ []standingpatterns.Pattern) []standingpatterns.FlagCount {
		loads.Add(1)
		loaded <- struct{}{}
		return nil
	})
	rules := []standingpatterns.Pattern{{ID: "one", Label: "First", Pattern: "x"}}

	cache.peekOrWarm(t.Context(), dir, rules)
	select {
	case <-loaded:
	case <-time.After(3 * time.Second):
		t.Fatal("first uncached warm did not run")
	}
	cache.mu.Lock()
	rowCount := len(cache.rows)
	cache.mu.Unlock()
	if rowCount != 0 {
		t.Fatalf("rows = %d, want no entries without complete watch coverage", rowCount)
	}
}

func TestStandingFlagCacheBoundsProjects(t *testing.T) {
	cache := newStandingFlagCache(func(context.Context, string, []standingpatterns.Pattern) []standingpatterns.FlagCount {
		return nil
	})
	for index := 0; index <= standingFlagProjectCap; index++ {
		cache.store(
			strconv.Itoa(index),
			standingFlagCacheRow{rulesHash: "rules"},
		)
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
}
