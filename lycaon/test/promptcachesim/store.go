package promptcachesim

import (
	"sync"
	"time"
)

// CacheEntry represents one provider-resident cached prefix interval.
type CacheEntry struct {
	Namespace    Namespace
	NamespaceKey string
	PrefixDigest string
	PrefixTokens int
	TTL          time.Duration
	// NoExpiry is true for local KV / residency scenarios with ColdAfter == 0
	// where only explicit eviction removes the entry.
	NoExpiry     bool
	PublishedAt  time.Time
	ExpiresAt    time.Time
	Evicted      bool
	EvictedAt    time.Time
	LastAccessAt time.Time
}

// IsReadableAt reports whether entry is published, not evicted, and unexpired
// at request start time. Exact TTL boundary (start == ExpiresAt) is expired.
func (e *CacheEntry) IsReadableAt(start time.Time) bool {
	if e == nil || e.Evicted {
		return false
	}
	if e.PublishedAt.After(start) {
		return false
	}
	if !e.NoExpiry && !e.ExpiresAt.After(start) {
		return false
	}
	return true
}

// Store holds provider-resident cache entries independently of host tracker state.
type Store struct {
	mu      sync.RWMutex
	entries map[string]map[string][]*CacheEntry // nsKey -> prefixDigest -> entries
}

// NewStore creates an empty provider cache store.
func NewStore() *Store {
	return &Store{
		entries: make(map[string]map[string][]*CacheEntry),
	}
}

// Put publishes a cache entry at publishedAt with lifetime ttl.
// If ttl <= 0, the entry does not expire by time and stays resident until evicted.
func (s *Store) Put(ns Namespace, prefixDigest string, prefixTokens int, ttl time.Duration, publishedAt time.Time) *CacheEntry {
	nsKey := ns.Key()
	entry := &CacheEntry{
		Namespace:    ns,
		NamespaceKey: nsKey,
		PrefixDigest: prefixDigest,
		PrefixTokens: prefixTokens,
		TTL:          ttl,
		NoExpiry:     ttl <= 0,
		PublishedAt:  publishedAt,
		LastAccessAt: publishedAt,
	}
	if ttl > 0 {
		entry.ExpiresAt = publishedAt.Add(ttl)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	byDigest, ok := s.entries[nsKey]
	if !ok {
		byDigest = make(map[string][]*CacheEntry)
		s.entries[nsKey] = byDigest
	}
	byDigest[prefixDigest] = append(byDigest[prefixDigest], entry)
	return entry
}

// Lookup searches for a readable entry matching (nsKey, prefixDigest) at start.
// Returns (entry, CauseCacheHit) on hit, or (nil, missCause) on miss.
func (s *Store) Lookup(nsKey, prefixDigest string, start time.Time) (*CacheEntry, EntryCause) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	byDigest := s.entries[nsKey]
	if byDigest == nil {
		return nil, CauseCold
	}
	list := byDigest[prefixDigest]
	if len(list) == 0 {
		return nil, CauseCold
	}
	var best *CacheEntry
	sawUnpublished := false
	sawEvicted := false
	sawExpired := false
	for _, e := range list {
		if e.IsReadableAt(start) {
			if best == nil || e.NoExpiry || (!best.NoExpiry && e.ExpiresAt.After(best.ExpiresAt)) {
				best = e
			}
			continue
		}
		switch {
		case !e.Evicted && e.PublishedAt.After(start):
			sawUnpublished = true
		case e.Evicted:
			sawEvicted = true
		case !e.NoExpiry && !e.ExpiresAt.After(start):
			sawExpired = true
		}
	}
	if best != nil {
		return best, CauseCacheHit
	}
	switch {
	case sawUnpublished:
		return nil, CauseUnpublished
	case sawEvicted:
		return nil, CauseEvicted
	case sawExpired:
		return nil, CauseExpired
	default:
		return nil, CauseCold
	}
}

// Renew extends an entry's ExpiresAt to max(ExpiresAt, accessTime + TTL).
func (s *Store) Renew(entry *CacheEntry, accessTime time.Time) {
	if entry == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry.LastAccessAt = accessTime
	if entry.NoExpiry || entry.TTL <= 0 {
		return
	}
	candidate := accessTime.Add(entry.TTL)
	if candidate.After(entry.ExpiresAt) {
		entry.ExpiresAt = candidate
	}
}

// Evict marks all entries matching the non-empty fields of ns as evicted at time at.
func (s *Store) Evict(ns Namespace, at time.Time) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for _, byDigest := range s.entries {
		for _, list := range byDigest {
			for _, e := range list {
				if !e.Evicted && namespaceMatches(e.Namespace, ns) {
					e.Evicted = true
					e.EvictedAt = at
					count++
				}
			}
		}
	}
	return count
}

// EvictReplica marks all entries belonging to replicaID as evicted at time at.
func (s *Store) EvictReplica(replicaID string, at time.Time) int {
	return s.Evict(Namespace{ReplicaID: replicaID}, at)
}

// EvictPrefix marks entries matching the non-empty fields of ns with
// PrefixTokens == prefixTokens as evicted at time at.
func (s *Store) EvictPrefix(ns Namespace, prefixTokens int, at time.Time) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for _, byDigest := range s.entries {
		for _, list := range byDigest {
			for _, e := range list {
				if !e.Evicted && e.PrefixTokens == prefixTokens && namespaceMatches(e.Namespace, ns) {
					e.Evicted = true
					e.EvictedAt = at
					count++
				}
			}
		}
	}
	return count
}

func namespaceMatches(actual, filter Namespace) bool {
	if filter.RouteID != "" && actual.RouteID != filter.RouteID {
		return false
	}
	if filter.Endpoint != "" && actual.Endpoint != filter.Endpoint {
		return false
	}
	if filter.Model != "" && actual.Model != filter.Model {
		return false
	}
	if filter.AccountScope != "" && actual.AccountScope != filter.AccountScope {
		return false
	}
	if filter.WorkspaceScope != "" && actual.WorkspaceScope != filter.WorkspaceScope {
		return false
	}
	if filter.ReplicaID != "" && actual.ReplicaID != filter.ReplicaID {
		return false
	}
	if filter.ControlsDigest != "" && actual.ControlsDigest != filter.ControlsDigest {
		return false
	}
	return true
}
