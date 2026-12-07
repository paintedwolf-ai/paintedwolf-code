package secretmatch

import (
	"container/list"
	"context"
	"crypto/sha256"
	"sync"
	"unsafe"
)

const (
	// screenCacheBudgetBytes bounds what the request-screening cache retains.
	screenCacheBudgetBytes = 12 << 20
	// ocrScreenCacheBudgetBytes bounds the OCR-tolerant cache.
	ocrScreenCacheBudgetBytes = 4 << 20
	// screenCacheEntryBytes is the retained size of an entry with no spans.
	screenCacheEntryBytes = 256
	// maxScreenCacheMatches bounds the spans one entry may retain.
	maxScreenCacheMatches = 1 << 16
	// screenCacheCompactMinPeak is the minimum historical entry count before
	// mass eviction rebuilds the map index to release retained Go map buckets.
	screenCacheCompactMinPeak = 256
)

// screenCacheKey is the content digest of a screened body.
type screenCacheKey [sha256.Size]byte

type screenCacheEntry struct {
	key    screenCacheKey
	hits   []Match
	charge int
}

// screenCache stores catalog spans by content digest, least recently used
// first out, within a byte budget.
type screenCache struct {
	mu          sync.Mutex
	budget      int
	charged     int
	peakEntries int
	entries     map[screenCacheKey]*list.Element
	recency     *list.List
}

func newScreenCache(budget int) *screenCache {
	return &screenCache{budget: budget, entries: map[screenCacheKey]*list.Element{}, recency: list.New()}
}

// retainedAllocBytes upper-bounds the Go heap allocation for n bytes,
// accounting for small size-class rounding and 8 KiB large-object pages.
func retainedAllocBytes(n int) int {
	if n <= 0 {
		return 0
	}
	if n >= 24<<10 {
		const pageSize = 8 << 10
		return (n + pageSize - 1) &^ (pageSize - 1)
	}
	return n + n/7 + 16
}

func screenCacheCharge(hits []Match) int {
	charge := screenCacheEntryBytes
	if len(hits) == 0 {
		return charge
	}
	charge += retainedAllocBytes(len(hits) * int(unsafe.Sizeof(Match{})))
	for i := range hits {
		h := &hits[i]
		charge += retainedAllocBytes(len(h.RuleID)) +
			retainedAllocBytes(len(h.Title)) +
			retainedAllocBytes(len(h.Severity)) +
			retainedAllocBytes(len(h.GenericShape)) +
			retainedAllocBytes(len(h.Fingerprint)) +
			retainedAllocBytes(len(h.VarName)) +
			retainedAllocBytes(len(h.Container)) +
			retainedAllocBytes(len(h.Source)) +
			retainedAllocBytes(len(h.Reference))
	}
	return charge
}

// get returns a detached span slice and marks the entry used.
func (c *screenCache) get(key screenCacheKey) ([]Match, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	c.recency.MoveToFront(el)
	hits := el.Value.(*screenCacheEntry).hits
	if len(hits) == 0 {
		return nil, true
	}
	out := make([]Match, len(hits))
	copy(out, hits)
	return out, true
}

// put remembers the catalog-pass spans for one body.
func (c *screenCache) put(key screenCacheKey, hits []Match) {
	if c == nil || len(hits) > maxScreenCacheMatches {
		return
	}
	charge := screenCacheCharge(hits)
	if charge > c.budget {
		return
	}
	var copied []Match
	if len(hits) > 0 {
		copied = make([]Match, len(hits))
		copy(copied, hits)
	}
	entry := &screenCacheEntry{key: key, hits: copied, charge: charge}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[key]; ok {
		c.recency.MoveToFront(el)
		return
	}
	for c.charged+entry.charge > c.budget {
		oldest := c.recency.Back()
		evicted := c.recency.Remove(oldest).(*screenCacheEntry)
		delete(c.entries, evicted.key)
		c.charged -= evicted.charge
	}
	if c.peakEntries >= screenCacheCompactMinPeak && len(c.entries)*2 <= c.peakEntries {
		rebuilt := make(map[screenCacheKey]*list.Element, len(c.entries)+1)
		for el := c.recency.Front(); el != nil; el = el.Next() {
			e := el.Value.(*screenCacheEntry)
			rebuilt[e.key] = el
		}
		c.entries = rebuilt
		c.peakEntries = len(c.entries)
	}
	c.entries[key] = c.recency.PushFront(entry)
	c.charged += entry.charge
	if len(c.entries) > c.peakEntries {
		c.peakEntries = len(c.entries)
	}
}

// screenCacheKeyFor retains only a body digest.
func screenCacheKeyFor(s string) screenCacheKey {
	return sha256.Sum256([]byte(s))
}

// catalogMatches returns cached or fresh catalog spans.
func (m *Matcher) catalogMatches(ctx context.Context, s string) []Match {
	if m == nil || (m.detector == nil && m.catalogScan == nil) {
		return nil
	}
	if s == "" {
		return m.scanCatalog(ctx, s)
	}
	key := screenCacheKeyFor(s)
	if hits, ok := m.screenCache.get(key); ok {
		return hits
	}
	hits := m.scanCatalog(ctx, s)
	// Canceled passes contain partial evidence.
	if ctx.Err() == nil {
		m.screenCache.put(key, hits)
	}
	return hits
}

func (m *Matcher) scanCatalog(ctx context.Context, s string) []Match {
	if m.catalogScan != nil {
		return m.catalogScan(ctx, s)
	}
	return m.runCatalog(ctx, s)
}
