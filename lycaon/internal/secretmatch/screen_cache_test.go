package secretmatch

import (
	"context"
	"runtime"
	"strings"
	"sync"
	"testing"
	"unsafe"

	"github.com/lycaon/lycaon/internal/testutil"
)

// bodyWith surrounds text with credential-free prose.
func bodyWith(text string) string {
	return strings.Repeat("the coordinator surveyed the workspace and cited paths\n", 40) +
		text + "\n" + strings.Repeat("no credential appears in this prose\n", 40)
}

func TestScreenCacheDoesNotChangeResults(t *testing.T) {
	ctx := context.Background()
	cached := loadBundled(t)
	uncached := loadBundled(t)
	uncached.screenCache = nil

	for name, body := range map[string]string{
		"aws":     bodyWith("aws_key = " + plantAWS),
		"github":  bodyWith("gh = " + plantGitHub),
		"nothing": bodyWith("port = 8080"),
	} {
		want := DedupeAndSort(uncached.screenRaw(ctx, body))
		// Twice: the first screen fills the cache, the second reads it.
		for pass := range 2 {
			got := DedupeAndSort(cached.screenRaw(ctx, body))
			if len(got) != len(want) {
				t.Fatalf("%s pass %d: %d hits, want %d", name, pass, len(got), len(want))
			}
			for i := range got {
				if got[i].RuleID != want[i].RuleID || got[i].Start != want[i].Start || got[i].End != want[i].End {
					t.Errorf("%s pass %d hit %d: %+v, want %+v", name, pass, i, got[i], want[i])
				}
			}
		}
	}
}

// Harvest evidence is applied after catalog-cache lookup.
func TestHarvestFoundInABodyAlreadyScreened(t *testing.T) {
	ctx := context.Background()
	m := loadBundled(t)
	body := bodyWith("db_dsn = postgres://svc:hunter2-not-a-shape@db.internal/app")

	if hits := m.screenRaw(ctx, body); len(hits) != 0 {
		t.Fatalf("body matched %d rule(s) before harvest; pick a value with no shape", len(hits))
	}

	// Add evidence after the catalog result is cached.
	m.SetHarvestSource(func(context.Context) []HarvestedValue {
		return []HarvestedValue{asContainerValue(HarvestedValue{
			Name: "DB_PASSWORD", Container: ".env", Secret: "hunter2-not-a-shape",
		})}
	})

	hits := m.screenRaw(ctx, body)
	if len(hits) == 0 {
		t.Fatal("a value harvested after the body was screened was not found — the cache outlived its evidence")
	}
	if hits[0].RuleID != HarvestRuleID {
		t.Errorf("rule = %q, want %q", hits[0].RuleID, HarvestRuleID)
	}
	if out, spans := redactMatches(body, hits); len(spans) != 1 || strings.Contains(out, "hunter2-not-a-shape") {
		t.Errorf("redaction n=%d left the value: %s", len(spans), out)
	}
}

// Suppression is applied after catalog-cache lookup.
func TestSuppressionAppliesToABodyAlreadyScreened(t *testing.T) {
	ctx := context.Background()
	m := loadBundled(t)
	// Suppression keys on the fingerprint, which is empty without one.
	fingerprinter, err := NewFingerprinter([]byte(strings.Repeat("k", fingerprintKeyBytes)))
	testutil.FailErr(t, "new fingerprinter", err)
	m.SetFingerprinter(fingerprinter)
	body := bodyWith("aws_key = " + plantAWS)

	before := m.screenRaw(ctx, body)
	if len(before) == 0 {
		t.Fatal("planted AWS key not detected")
	}
	fp := before[0].Fingerprint
	if fp == "" {
		t.Fatal("hit carries no fingerprint; suppression cannot key on it")
	}

	m.SetIgnoredSource(func(context.Context) map[SecretFingerprint]bool {
		return map[SecretFingerprint]bool{fp: true}
	})
	for _, hit := range m.screenRaw(ctx, body) {
		if hit.Fingerprint == fp {
			t.Fatal("an ignored fingerprint still matched from cache")
		}
	}
}

func TestScreenCacheIncludesShortBodies(t *testing.T) {
	ctx := context.Background()
	m := loadBundled(t)
	short := "aws_key = " + plantAWS
	m.screenRaw(ctx, short)
	if got := len(m.screenCache.entries); got != 1 {
		t.Errorf("cache holds %d entr(ies) for a short field, want 1", got)
	}
}

// Eviction depends only on cache state.
func TestScreenCacheEvictsOldestBeyondItsBound(t *testing.T) {
	oneHit := []Match{{RuleID: "r", Start: 0, End: 1}}
	entryCharge := screenCacheCharge(oneHit)
	const capacity = 64
	c := newScreenCache(capacity * entryCharge)
	first := screenCacheKeyFor("body 0")
	for i := range capacity + 32 {
		c.put(screenCacheKeyFor("body "+itoa(i)), []Match{{RuleID: "r", Start: i, End: i + 1}})
	}
	if c.charged > c.budget {
		t.Errorf("charged bytes = %d, want <= %d", c.charged, c.budget)
	}
	if got := c.recency.Len(); got != len(c.entries) {
		t.Errorf("recency (%d) and entries (%d) disagree", got, len(c.entries))
	}
	if _, ok := c.get(first); ok {
		t.Error("the oldest entry survived eviction")
	}
	if _, ok := c.get(screenCacheKeyFor("body " + itoa(capacity+31))); !ok {
		t.Error("the newest entry was evicted")
	}
}

// Oversized results do not displace existing entries.
func TestScreenCacheRefusesAnOversizedResult(t *testing.T) {
	c := newScreenCache(4096)
	c.put(screenCacheKeyFor("small"), []Match{{RuleID: "r"}})
	c.put(screenCacheKeyFor("too-many-spans"), make([]Match, maxScreenCacheMatches+1))
	c.put(screenCacheKeyFor("over-budget"), []Match{{RuleID: "r", GenericShape: strings.Repeat("x", 4096)}})
	if _, ok := c.get(screenCacheKeyFor("too-many-spans")); ok {
		t.Error("a result exceeding maxScreenCacheMatches was cached")
	}
	if _, ok := c.get(screenCacheKeyFor("over-budget")); ok {
		t.Error("a result exceeding the byte budget was cached")
	}
	if _, ok := c.get(screenCacheKeyFor("small")); !ok {
		t.Error("an oversized put evicted an existing entry")
	}
}

// Canceled passes are partial and are not cached.
func TestCanceledScreenIsNotCached(t *testing.T) {
	m := loadBundled(t)
	body := bodyWith("aws_key = " + plantAWS)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.catalogScan = func(ctx context.Context, s string) []Match {
		cancel()
		return m.runCatalog(ctx, s)
	}
	m.screenRaw(ctx, body)
	if got := len(m.screenCache.entries); got != 0 {
		t.Errorf("cache holds %d entr(ies) from a canceled screen, want 0", got)
	}
	m.catalogScan = nil
	// Positive control: a completed catalog scan populates the cache.
	if hits := m.screenRaw(context.Background(), body); len(hits) == 0 {
		t.Fatal("completed screen missed planted AWS key")
	}
	if got := len(m.screenCache.entries); got != 1 {
		t.Errorf("cache holds %d entr(ies) after completed screen, want 1", got)
	}
}

// Cached spans are copied for each caller.
func TestCachedHitsAreCopiedPerCaller(t *testing.T) {
	ctx := context.Background()
	m := loadBundled(t)
	body := bodyWith("aws_key = " + plantAWS)

	first := m.screenRaw(ctx, body)
	if len(first) == 0 {
		t.Fatal("planted AWS key not detected")
	}
	firstStart := first[0].Start
	first[0].Start = -999

	second := m.screenRaw(ctx, body)
	if second[0].Start != firstStart {
		t.Errorf("second caller saw Start=%d after the first mutated its slice; want %d", second[0].Start, firstStart)
	}
}

// Exercises the real bundled Matcher screening path across repeated requests
// with 5,000 interleaved unrelated bodies, observing catalog misses via a
// test-owned counting closure wrapping m.runCatalog.
func TestProductionScreenPathResidencyAcrossInterleavedBodies(t *testing.T) {
	ctx := context.Background()
	m := loadBundled(t)
	scans := 0
	m.catalogScan = func(ctx context.Context, s string) []Match {
		scans++
		return m.runCatalog(ctx, s)
	}
	live := []string{
		bodyWith("aws_key = " + plantAWS),
		bodyWith("gh = " + plantGitHub),
		bodyWith("port = 8080"),
	}

	for _, body := range live {
		_ = m.ScreenLabeledContext(ctx, "", body)
	}
	if scans != len(live) {
		t.Fatalf("initial production catalog scans = %d, want %d", scans, len(live))
	}

	const interleaved = 5000
	for i := range interleaved {
		_ = m.ScreenLabeledContext(ctx, "", "unrelated-body-"+itoa(i))
	}
	afterInterleaved := scans
	if afterInterleaved != len(live)+interleaved {
		t.Fatalf("catalog scans after interleaved bodies = %d, want %d", afterInterleaved, len(live)+interleaved)
	}

	for _, body := range live {
		_ = m.ScreenLabeledContext(ctx, "", body)
	}
	if rescans := scans - afterInterleaved; rescans != 0 {
		t.Fatalf("production path rescanned %d live bodies after %d interleaved bodies, want 0", rescans, interleaved)
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}

// Over-budget puts compute their charge before copying the hit slice.
func TestScreenCacheOverBudgetPutDoesNotCopyHits(t *testing.T) {
	c := newScreenCache(4096)
	oversized := make([]Match, 32)
	for i := range oversized {
		oversized[i] = Match{
			RuleID:       "gitleaks:test-rule",
			GenericShape: strings.Repeat("a", 64),
			Fingerprint:  SecretFingerprint(strings.Repeat("f", 64)),
		}
	}
	if screenCacheCharge(oversized) <= c.budget {
		t.Fatalf("test fixture charge %d must exceed budget %d", screenCacheCharge(oversized), c.budget)
	}
	key := screenCacheKeyFor("over-budget-no-copy")
	allocs := testing.AllocsPerRun(50, func() {
		c.put(key, oversized)
	})
	if allocs != 0 {
		t.Fatalf("over-budget put performed %.0f allocs/op, want 0", allocs)
	}
}

func makeSpanHeavyHits(budget, targetBytes int) []Match {
	limit := min(targetBytes, budget)
	matchBytes := int(unsafe.Sizeof(Match{}))
	hits := make([]Match, 0, 1024)
	strCharge := 0
	for i := 0; i < maxScreenCacheMatches; i++ {
		h := Match{
			RuleID:       "gitleaks:rule-" + itoa(i),
			Title:        "Credential title " + itoa(i),
			Severity:     "critical",
			Start:        i * 32,
			End:          i*32 + 24,
			GenericShape: strings.Repeat("a", 25) + itoa(i),
			Fingerprint:  SecretFingerprint(strings.Repeat("f", 33) + itoa(i)),
			Source:       SourceShapeRule,
		}
		hStr := retainedAllocBytes(len(h.RuleID)) +
			retainedAllocBytes(len(h.Title)) +
			retainedAllocBytes(len(h.Severity)) +
			retainedAllocBytes(len(h.GenericShape)) +
			retainedAllocBytes(len(h.Fingerprint)) +
			retainedAllocBytes(len(h.Source))
		nextTotal := screenCacheEntryBytes + retainedAllocBytes((len(hits)+1)*matchBytes) + strCharge + hStr
		if nextTotal > limit {
			break
		}
		hits = append(hits, h)
		strCharge += hStr
	}
	for len(hits) > 1 && screenCacheCharge(hits) > limit {
		hits = hits[:len(hits)-1]
	}
	// Pad the last hit so a full-budget entry leaves < screenCacheEntryBytes spare.
	if rem := limit - screenCacheCharge(hits); len(hits) > 0 && rem > 64 {
		last := &hits[len(hits)-1]
		base := last.GenericShape
		baseCharge := screenCacheCharge(hits) - retainedAllocBytes(len(base))
		lo, hi := 0, rem
		for lo < hi {
			mid := (lo + hi + 1) / 2
			if baseCharge+retainedAllocBytes(len(base)+mid) <= limit {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		last.GenericShape = base + strings.Repeat("x", lo)
	}
	return hits
}

// Mixed small+large entries after mass eviction stay within the byte budget.
func TestScreenCacheRetainedHeapAfterMassEviction(t *testing.T) {
	for _, tc := range []struct {
		name   string
		budget int
	}{
		{name: "ordinary-12MiB", budget: screenCacheBudgetBytes},
		{name: "ocr-4MiB", budget: ocrScreenCacheBudgetBytes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, mode := range []struct {
				name       string
				prefill    bool
				targetFrac int // percentage of budget for the large entry
			}{
				{name: "fresh-full", prefill: false, targetFrac: 100},
				{name: "evict-all", prefill: true, targetFrac: 100},
				{name: "evict-half", prefill: true, targetFrac: 55},
			} {
				t.Run(mode.name, func(t *testing.T) {
					var before, after runtime.MemStats
					runtime.GC()
					runtime.GC()
					runtime.ReadMemStats(&before)

					c := newScreenCache(tc.budget)
					if mode.prefill {
						fillCount := tc.budget / screenCacheEntryBytes
						for i := range fillCount {
							c.put(screenCacheKeyFor("empty-"+itoa(i)), nil)
						}
					}
					targetBytes := tc.budget * mode.targetFrac / 100
					c.put(screenCacheKeyFor("large-entry"), makeSpanHeavyHits(tc.budget, targetBytes))

					runtime.GC()
					runtime.GC()
					runtime.ReadMemStats(&after)
					entries := len(c.entries)
					peak := c.peakEntries
					charged := c.charged
					runtime.KeepAlive(c)

					var delta uint64
					if after.HeapAlloc > before.HeapAlloc {
						delta = after.HeapAlloc - before.HeapAlloc
					}
					t.Logf("budget=%d charged=%d entries=%d peak=%d heap_delta=%d",
						tc.budget, charged, entries, peak, delta)
					if delta > uint64(tc.budget) {
						t.Fatalf("retained heap delta %d exceeds budget %d (charged=%d entries=%d peak=%d)",
							delta, tc.budget, charged, entries, peak)
					}
					if mode.name == "evict-all" && (entries != 1 || peak != 1) {
						t.Fatalf("after full eviction entries=%d peak=%d, want 1 and 1", entries, peak)
					}
				})
			}
		})
	}
}

func TestScreenCacheConcurrentAccessAndEviction(t *testing.T) {
	const budget = 160 * screenCacheEntryBytes
	c := newScreenCache(budget)
	// Pre-populate past screenCacheCompactMinPeak so concurrent writers trigger compaction.
	smallCache := newScreenCache(screenCacheCompactMinPeak * 2 * screenCacheEntryBytes)
	for i := range screenCacheCompactMinPeak * 2 {
		smallCache.put(screenCacheKeyFor("seed-"+itoa(i)), nil)
	}

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 200 {
				k := screenCacheKeyFor("k-" + itoa(id) + "-" + itoa(i%40))
				switch i % 4 {
				case 0:
					c.put(k, nil)
					smallCache.put(k, nil)
				case 1:
					hits := []Match{{RuleID: "r-" + itoa(i), GenericShape: "a1b2", Start: 1, End: 5}}
					c.put(k, hits)
					if got, ok := c.get(k); ok && len(got) > 0 {
						got[0].Start = -1
					}
				case 2:
					large := make([]Match, 20)
					c.put(k, large)
					smallCache.put(k, make([]Match, 250))
				case 3:
					oversized := []Match{{RuleID: "big", GenericShape: strings.Repeat("x", budget)}}
					c.put(k, oversized)
				}
			}
		}(g)
	}
	wg.Wait()

	for _, sc := range []*screenCache{c, smallCache} {
		sc.mu.Lock()
		if sc.charged > sc.budget {
			t.Errorf("charged %d exceeds budget %d", sc.charged, sc.budget)
		}
		if len(sc.entries) != sc.recency.Len() {
			t.Errorf("entries %d != recency %d", len(sc.entries), sc.recency.Len())
		}
		sc.mu.Unlock()
	}
}

func TestScreenCacheStoresNoRawSecretContent(t *testing.T) {
	ctx := context.Background()
	m := loadBundled(t)
	secrets := []string{plantAWS, plantGitHub}
	bodies := []string{
		bodyWith("aws_key = " + plantAWS),
		bodyWith("gh = " + plantGitHub),
	}
	for _, body := range bodies {
		if hits := m.ScreenContext(ctx, body); len(hits) == 0 {
			t.Fatalf("expected catalog hit for secret body")
		}
		if hits := m.ScreenOCRContext(ctx, body); len(hits) == 0 {
			t.Fatalf("expected OCR catalog hit for secret body")
		}
	}
	for name, sc := range map[string]*screenCache{
		"ordinary": m.screenCache,
		"ocr":      m.ocr.cache,
	} {
		sc.mu.Lock()
		if len(sc.entries) == 0 {
			sc.mu.Unlock()
			t.Fatalf("%s cache unexpectedly empty", name)
		}
		for key, el := range sc.entries {
			entry := el.Value.(*screenCacheEntry)
			keyStr := string(key[:])
			for _, sec := range secrets {
				if strings.Contains(keyStr, sec) {
					t.Errorf("%s cache key contains raw secret", name)
				}
				for _, h := range entry.hits {
					for _, field := range []string{
						h.RuleID, h.Title, h.Severity, h.GenericShape,
						string(h.Fingerprint), h.VarName, h.Container,
						string(h.Source), h.Reference,
					} {
						if strings.Contains(field, sec) {
							t.Errorf("%s cached Match field %q contains raw secret", name, field)
						}
					}
				}
			}
		}
		sc.mu.Unlock()
	}
}
