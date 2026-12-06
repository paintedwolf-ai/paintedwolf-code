package secretmatch

import (
	"context"
	"fmt"
	"math/rand/v2"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// newCountingMatcher builds a Matcher wired to the production screenRaw /
// catalogMatches / screenCache path with a counting catalog scanner.
func newCountingMatcher(budget int, hits func(body string) []Match) (*Matcher, map[string]int) {
	byBody := map[string]int{}
	m := &Matcher{
		screenCache: newScreenCache(budget),
		catalogHook: catalogScanHook{
			fn: func(_ context.Context, body string) []Match {
				byBody[body]++
				if hits != nil {
					return hits(body)
				}
				return nil
			},
		},
	}
	return m, byBody
}

func randomMatches(rng *rand.Rand, maxSpans int) []Match {
	n := rng.IntN(maxSpans + 1)
	if n == 0 {
		return nil
	}
	hits := make([]Match, n)
	for i := range hits {
		hits[i] = Match{
			RuleID:       "r",
			Start:        i * 10,
			End:          i*10 + 5,
			GenericShape: strings.Repeat("a", rng.IntN(24)),
			Fingerprint:  SecretFingerprint(strings.Repeat("f", rng.IntN(32))),
		}
	}
	return hits
}

// I4: Content in use is never rescanned while entries used since its last use
// charge less than budget minus its own charge.
func TestScreenCacheInvariantI4ContentInUseNeverRescanned(t *testing.T) {
	ctx := context.Background()

	t.Run("FullBudgetRange", func(t *testing.T) {
		cases := []struct{ n, k int }{
			{1, 0},
			{1, 40000},
			{8000, 0},
			{8000, 40000},
		}
		rng := rand.New(rand.NewPCG(401, 402))
		for range 12 {
			n := 1 + rng.IntN(8000)
			k := rng.IntN(40001)
			cases = append(cases, struct{ n, k int }{n, k})
		}

		for idx, tc := range cases {
			totalCharge := (tc.n + tc.k) * screenCacheEntryBytes
			if totalCharge > screenCacheBudgetBytes {
				continue
			}
			m, _ := newCountingMatcher(screenCacheBudgetBytes, nil)
			for i := range tc.n {
				m.ScreenContext(ctx, "req-"+strconv.Itoa(i))
			}
			if got := m.CatalogScanCount(); got != int64(tc.n) {
				t.Fatalf("case %d (N=%d, K=%d): initial catalog scans = %d, want %d", idx, tc.n, tc.k, got, tc.n)
			}
			for i := range tc.k {
				m.ScreenContext(ctx, "unrelated-"+strconv.Itoa(i))
			}
			beforeSecond := m.CatalogScanCount()
			for i := range tc.n {
				m.ScreenContext(ctx, "req-"+strconv.Itoa(i))
			}
			if rescans := m.CatalogScanCount() - beforeSecond; rescans != 0 {
				t.Fatalf("case %d (N=%d, K=%d): rescanned %d bodies on second pass, want 0", idx, tc.n, tc.k, rescans)
			}
		}
	})

	t.Run("ExactChargeResidencyWithSpans", func(t *testing.T) {
		rng := rand.New(rand.NewPCG(403, 404))
		for trial := range 30 {
			budget := (16 + rng.IntN(128)) * screenCacheEntryBytes
			hitsByBody := make(map[string][]Match)
			m, _ := newCountingMatcher(budget, func(body string) []Match {
				return hitsByBody[body]
			})
			target := "target-" + strconv.Itoa(trial)
			targetHits := randomMatches(rng, 4)
			targetCharge := screenCacheCharge(targetHits)
			if targetCharge > budget {
				continue
			}
			hitsByBody[target] = targetHits
			m.ScreenContext(ctx, target)

			remaining := budget - targetCharge
			interleavedCharge := 0
			for seq := 0; ; seq++ {
				body := fmt.Sprintf("other-%d-%d", trial, seq)
				hits := randomMatches(rng, 4)
				ch := screenCacheCharge(hits)
				if interleavedCharge+ch > remaining {
					break
				}
				hitsByBody[body] = hits
				m.ScreenContext(ctx, body)
				interleavedCharge += ch
			}

			before := m.CatalogScanCount()
			m.ScreenContext(ctx, target)
			if m.CatalogScanCount() != before {
				t.Fatalf("trial %d: target (charge=%d) was rescanned after interleavedCharge=%d <= budget-charge=%d (budget=%d)",
					trial, targetCharge, interleavedCharge, remaining, budget)
			}
		}
	})
}

// I5: A growing session scans only what is new.
func TestScreenCacheInvariantI5GrowingSessionScansOnlyNew(t *testing.T) {
	ctx := context.Background()

	t.Run("SessionWorkload", func(t *testing.T) {
		const requests = 60
		for _, shape := range []struct{ live, fresh, foreign int }{
			{1000, 30, 20},
			{1500, 30, 20},
			{1700, 30, 20},
			{2500, 30, 20},
		} {
			t.Run(fmt.Sprintf("live=%d", shape.live), func(t *testing.T) {
				m, byBody := newCountingMatcher(screenCacheBudgetBytes, nil)
				live := make([]string, shape.live)
				for i := range live {
					live[i] = "live-" + strconv.Itoa(i)
				}
				seq := 0
				for range requests {
					for _, b := range live {
						m.ScreenContext(ctx, b)
					}
					for range shape.fresh {
						seq++
						b := "fresh-" + strconv.Itoa(seq)
						live = append(live, b)
						m.ScreenContext(ctx, b)
					}
					for range shape.foreign {
						seq++
						m.ScreenContext(ctx, "foreign-"+strconv.Itoa(seq))
					}
				}
				for _, b := range live {
					if got := byBody[b]; got != 1 {
						t.Fatalf("live body %q scanned %d times across %d requests, want 1", b, got, requests)
					}
				}
				wantTotal := int64(len(live) + requests*shape.foreign)
				if got := m.CatalogScanCount(); got != wantTotal {
					t.Fatalf("total catalog scans = %d, want %d (exact distinct bodies)", got, wantTotal)
				}
			})
		}
	})

	t.Run("RandomGrowingSubsets", func(t *testing.T) {
		rng := rand.New(rand.NewPCG(501, 502))
		for trial := range 20 {
			m, byBody := newCountingMatcher(screenCacheBudgetBytes, nil)
			live := make([]string, 200+rng.IntN(1000))
			for i := range live {
				live[i] = fmt.Sprintf("t%d-init-%d", trial, i)
			}
			seq := 0
			const steps = 40
			for step := range steps {
				for _, b := range live {
					prev := byBody[b]
					m.ScreenContext(ctx, b)
					if prev > 0 && byBody[b] != prev {
						t.Fatalf("trial %d step %d: retained live body %q was rescanned (%d -> %d)", trial, step, b, prev, byBody[b])
					}
				}
				next := make([]string, 0, len(live)+40)
				for _, b := range live {
					if rng.IntN(10) < 8 {
						next = append(next, b)
					}
				}
				added := 10 + rng.IntN(40)
				for range added {
					seq++
					next = append(next, fmt.Sprintf("t%d-new-%d", trial, seq))
				}
				live = next
				unrelated := rng.IntN(300)
				for range unrelated {
					seq++
					m.ScreenContext(ctx, fmt.Sprintf("t%d-foreign-%d", trial, seq))
				}
			}
		}
	})
}

type refLRUEntry struct {
	key    screenCacheKey
	charge int
}

type refLRU struct {
	budget, charged int
	order           []refLRUEntry // index 0 is most recently used
}

func (r *refLRU) indexOf(key screenCacheKey) int {
	for i := range r.order {
		if r.order[i].key == key {
			return i
		}
	}
	return -1
}

func (r *refLRU) moveToFront(idx int) {
	if idx <= 0 {
		return
	}
	e := r.order[idx]
	copy(r.order[1:idx+1], r.order[0:idx])
	r.order[0] = e
}

func (r *refLRU) get(key screenCacheKey) bool {
	idx := r.indexOf(key)
	if idx < 0 {
		return false
	}
	r.moveToFront(idx)
	return true
}

func (r *refLRU) put(key screenCacheKey, hits []Match) {
	charge := screenCacheCharge(hits)
	if len(hits) > maxScreenCacheMatches || charge > r.budget {
		return
	}
	if idx := r.indexOf(key); idx >= 0 {
		r.moveToFront(idx)
		return
	}
	for r.charged+charge > r.budget {
		last := r.order[len(r.order)-1]
		r.order = r.order[:len(r.order)-1]
		r.charged -= last.charge
	}
	r.order = append([]refLRUEntry{{key: key, charge: charge}}, r.order...)
	r.charged += charge
}

// I6: The cache stays inside its budget, evicts LRU, charges honestly, and
// keeps ordinary and OCR caches separate summing to 16 MiB.
func TestScreenCacheInvariantI6BudgetAndLRU(t *testing.T) {
	t.Run("BudgetAndLRUOrder", func(t *testing.T) {
		rng := rand.New(rand.NewPCG(601, 602))
		for trial := range 25 {
			budget := (4 + rng.IntN(24)) * screenCacheEntryBytes
			c := newScreenCache(budget)
			ref := &refLRU{budget: budget}

			keyPool := make([]screenCacheKey, 32)
			for i := range keyPool {
				keyPool[i] = screenCacheKeyFor(fmt.Sprintf("pool-%d-%d", trial, i))
			}

			for op := range 250 {
				key := keyPool[rng.IntN(len(keyPool))]
				if rng.IntN(3) == 0 {
					_, gotOK := c.get(key)
					wantOK := ref.get(key)
					if gotOK != wantOK {
						t.Fatalf("trial %d op %d: get hit=%v, want %v", trial, op, gotOK, wantOK)
					}
				} else {
					var hits []Match
					if rng.IntN(20) == 0 {
						// Occasionally attempt an over-budget entry.
						hits = []Match{{RuleID: "big", GenericShape: strings.Repeat("z", budget+1)}}
					} else {
						hits = randomMatches(rng, 5)
					}
					c.put(key, hits)
					ref.put(key, hits)
				}

				if c.charged > c.budget {
					t.Fatalf("trial %d op %d: charged=%d exceeds budget=%d", trial, op, c.charged, c.budget)
				}
				if c.charged != ref.charged {
					t.Fatalf("trial %d op %d: charged=%d, ref=%d", trial, op, c.charged, ref.charged)
				}
				if c.recency.Len() != len(c.entries) || len(c.entries) != len(ref.order) {
					t.Fatalf("trial %d op %d: len(recency)=%d len(entries)=%d ref=%d",
						trial, op, c.recency.Len(), len(c.entries), len(ref.order))
				}
				idx := 0
				sum := 0
				for el := c.recency.Front(); el != nil; el = el.Next() {
					entry := el.Value.(*screenCacheEntry)
					if entry.key != ref.order[idx].key || entry.charge != ref.order[idx].charge {
						t.Fatalf("trial %d op %d pos %d: LRU order diverged from reference", trial, op, idx)
					}
					sum += entry.charge
					idx++
				}
				if sum != c.charged {
					t.Fatalf("trial %d op %d: summed charge=%d, tracked charged=%d", trial, op, sum, c.charged)
				}
			}
		}
	})

	t.Run("HonestCharge", func(t *testing.T) {
		const n = 40000
		var before, after runtime.MemStats
		runtime.GC()
		runtime.GC()
		runtime.ReadMemStats(&before)

		c := newScreenCache(screenCacheBudgetBytes)
		for i := range n {
			c.put(screenCacheKeyFor("honest-"+strconv.Itoa(i)), nil)
		}

		runtime.GC()
		runtime.GC()
		runtime.ReadMemStats(&after)
		retained := len(c.entries)
		runtime.KeepAlive(c)

		if retained != n {
			t.Fatalf("retained %d entries, want %d", retained, n)
		}
		var growth uint64
		if after.HeapAlloc > before.HeapAlloc {
			growth = after.HeapAlloc - before.HeapAlloc
		}
		perEntry := growth / uint64(retained)
		if perEntry > screenCacheEntryBytes {
			t.Fatalf("retained heap growth per empty entry = %d bytes, exceeds screenCacheEntryBytes=%d",
				perEntry, screenCacheEntryBytes)
		}
	})

	t.Run("SeparateOrdinaryAndOCRCaches", func(t *testing.T) {
		m := loadBundled(t)
		if m.screenCache == nil || m.ocr == nil || m.ocr.cache == nil {
			t.Fatal("bundled matcher missing ordinary or OCR screen cache")
		}
		if m.screenCache == m.ocr.cache {
			t.Fatal("ordinary and OCR screen caches share the same instance")
		}
		if m.screenCache.budget != screenCacheBudgetBytes {
			t.Errorf("ordinary cache budget = %d, want %d", m.screenCache.budget, screenCacheBudgetBytes)
		}
		if m.ocr.cache.budget != ocrScreenCacheBudgetBytes {
			t.Errorf("OCR cache budget = %d, want %d", m.ocr.cache.budget, ocrScreenCacheBudgetBytes)
		}
		if total := m.screenCache.budget + m.ocr.cache.budget; total != 16<<20 {
			t.Errorf("ordinary + OCR cache budgets = %d, want %d (16 MiB)", total, 16<<20)
		}

		kOrd := screenCacheKeyFor("ordinary-only")
		kOCR := screenCacheKeyFor("ocr-only")
		m.screenCache.put(kOrd, nil)
		m.ocr.cache.put(kOCR, nil)
		if _, ok := m.ocr.cache.get(kOrd); ok {
			t.Error("ordinary cache entry leaked into OCR cache")
		}
		if _, ok := m.screenCache.get(kOCR); ok {
			t.Error("OCR cache entry leaked into ordinary cache")
		}
	})
}
