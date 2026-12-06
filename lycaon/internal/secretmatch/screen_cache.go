package secretmatch

import (
	"container/list"
	"context"
	"crypto/sha256"
	"sync"
	"sync/atomic"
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
	mu      sync.Mutex
	budget  int
	charged int
	entries map[screenCacheKey]*list.Element
	recency *list.List
}

func newScreenCache(budget int) *screenCache {
	return &screenCache{budget: budget, entries: map[screenCacheKey]*list.Element{}, recency: list.New()}
}

func screenCacheCharge(hits []Match) int {
	charge := screenCacheEntryBytes + len(hits)*int(unsafe.Sizeof(Match{}))
	for i := range hits {
		charge += len(hits[i].GenericShape) + len(hits[i].Fingerprint)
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
	return append([]Match(nil), el.Value.(*screenCacheEntry).hits...), true
}

// put remembers the catalog-pass spans for one body.
func (c *screenCache) put(key screenCacheKey, hits []Match) {
	if c == nil || len(hits) > maxScreenCacheMatches {
		return
	}
	entry := &screenCacheEntry{key: key, hits: append([]Match(nil), hits...)}
	entry.charge = screenCacheCharge(entry.hits)
	if entry.charge > c.budget {
		return
	}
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
	c.entries[key] = c.recency.PushFront(entry)
	c.charged += entry.charge
}

// screenCacheKeyFor retains only a body digest.
func screenCacheKeyFor(s string) screenCacheKey {
	return sha256.Sum256([]byte(s))
}

type catalogScanHook struct {
	scans atomic.Int64
	fn    func(context.Context, string) []Match
}

// CatalogScanCount returns the number of catalog passes executed by m.
func (m *Matcher) CatalogScanCount() int64 {
	if m == nil {
		return 0
	}
	return m.catalogHook.scans.Load()
}

// catalogMatches returns cached or fresh catalog spans.
func (m *Matcher) catalogMatches(ctx context.Context, s string) []Match {
	if m == nil || (m.detector == nil && m.catalogHook.fn == nil) {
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
	m.catalogHook.scans.Add(1)
	if m.catalogHook.fn != nil {
		return m.catalogHook.fn(ctx, s)
	}
	return m.runCatalog(ctx, s)
}
