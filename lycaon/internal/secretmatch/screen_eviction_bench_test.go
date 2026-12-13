package secretmatch

import (
	"strconv"
	"testing"
)

// Each invocation uses a private cache. Inspecting entries directly leaves the
// chosen body's recency unchanged throughout setup.
func evictActiveBody(tb testing.TB, cache *screenCache, key screenCacheKey) {
	tb.Helper()
	if cache.entries[key] == nil {
		tb.Fatal("active body absent before filler")
	}
	maxFiller := cache.budget/screenCacheCharge(nil) + 1
	for i := range maxFiller {
		cache.put(screenCacheKeyFor("filler entry "+strconv.Itoa(i)), nil)
		if cache.entries[key] == nil {
			return
		}
	}
	tb.Fatalf("active body survived %d distinct filler entries", maxFiller)
}

func TestEvictedActiveBodyRescansAndRepopulates(t *testing.T) {
	body := syntheticTranscript(180 << 10)[0].text
	m, _, byBody := newCountingMatcher(screenCacheBudgetBytes, nil)
	screen := func() { m.ScreenLabeledContext(t.Context(), "", body) }
	key := screenCacheKeyFor(body)
	screen()
	evictActiveBody(t, m.screenCache, key)
	screen()
	if m.screenCache.entries[key] == nil || byBody[body] != 2 {
		t.Fatalf("rescreen did not repopulate active body: scans=%d", byBody[body])
	}
	screen()
	if byBody[body] != 2 {
		t.Fatal("repopulated body missed on its next access")
	}
}

func BenchmarkScreenAfterActiveEviction(b *testing.B) {
	body := syntheticTranscript(180 << 10)[0].text
	key := screenCacheKeyFor(body)
	m := benchMatcher(b)
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		b.StopTimer()
		m.screenCache = newScreenCache(screenCacheBudgetBytes)
		m.ScreenLabeledContext(b.Context(), "", body)
		evictActiveBody(b, m.screenCache, key)
		b.StartTimer()
		m.ScreenLabeledContext(b.Context(), "", body)
		b.StopTimer()
		if m.screenCache.entries[key] == nil {
			b.Fatal("rescreen failed to cache active body")
		}
		b.StartTimer()
	}
}
