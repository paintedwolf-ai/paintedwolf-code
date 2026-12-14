package promptcachesim

import (
	"sync"
	"time"
)

// RenewalEvent records one event-time TTL extension triggered by a cache read.
// A renewal only takes effect for queries whose start time is >= AccessAt.
type RenewalEvent struct {
	AccessAt     time.Time
	NewExpiresAt time.Time
}

// CacheEntry represents one provider-resident cached prefix interval.
type CacheEntry struct {
	Namespace     Namespace
	NamespaceKey  string
	PrefixDigest  string
	PrefixTokens  int
	TTL           time.Duration
	NoExpiry      bool
	PublishedAt   time.Time
	BaseExpiresAt time.Time
	Renewals      []RenewalEvent
	Evicted       bool
	EvictedAt     time.Time
	LastAccessAt  time.Time
}

// EffectiveExpiresAt evaluates the entry's expiry at queryStart using only
// renewals with AccessAt <= queryStart.
func (e *CacheEntry) EffectiveExpiresAt(queryStart time.Time) time.Time {
	exp := e.BaseExpiresAt
	for _, r := range e.Renewals {
		if !r.AccessAt.After(queryStart) && r.NewExpiresAt.After(exp) {
			exp = r.NewExpiresAt
		}
	}
	return exp
}

// IsReadableAt reports whether entry is published, not evicted as of queryStart,
// and unexpired as of queryStart. Exact TTL boundary (queryStart == EffectiveExpiresAt)
// is expired.
func (e *CacheEntry) IsReadableAt(queryStart time.Time) bool {
	if e == nil {
		return false
	}
	if e.PublishedAt.After(queryStart) {
		return false
	}
	if e.Evicted && !e.EvictedAt.After(queryStart) {
		return false
	}
	if !e.NoExpiry && !e.EffectiveExpiresAt(queryStart).After(queryStart) {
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
		entry.BaseExpiresAt = publishedAt.Add(ttl)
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
	var bestExp time.Time
	sawUnpublished := false
	sawEvicted := false
	sawExpired := false
	for _, e := range list {
		if e.IsReadableAt(start) {
			exp := e.EffectiveExpiresAt(start)
			if best == nil || e.NoExpiry || (!best.NoExpiry && exp.After(bestExp)) {
				best = e
				bestExp = exp
			}
			continue
		}
		switch {
		case e.Evicted && !e.EvictedAt.After(start):
			sawEvicted = true
		case e.PublishedAt.After(start):
			sawUnpublished = true
		case !e.NoExpiry && !e.EffectiveExpiresAt(start).After(start):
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

// Renew records an event-time renewal at accessTime. Queries starting before
// accessTime will not see this renewal.
func (s *Store) Renew(entry *CacheEntry, accessTime time.Time) {
	if entry == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if accessTime.After(entry.LastAccessAt) {
		entry.LastAccessAt = accessTime
	}
	if entry.NoExpiry || entry.TTL <= 0 {
		return
	}
	entry.Renewals = append(entry.Renewals, RenewalEvent{
		AccessAt:     accessTime,
		NewExpiresAt: accessTime.Add(entry.TTL),
	})
}

// EvictAt marks only already-resident entries (PublishedAt <= at) matching the
// non-empty fields of ns as evicted at time at. Future publications (PublishedAt > at)
// remain unaffected and readable at t >= PublishedAt.
func (s *Store) EvictAt(at time.Time, ns Namespace) int {
	return s.evictFiltered(at, ns, false, -1)
}

// Evict is a convenience alias for EvictAt(at, ns) (resident-only at event time).
func (s *Store) Evict(ns Namespace, at time.Time) int {
	return s.EvictAt(at, ns)
}

// EvictInFlightAt invalidates matching entries including in-flight publications
// whose PublishedAt > at.
func (s *Store) EvictInFlightAt(at time.Time, ns Namespace) int {
	return s.evictFiltered(at, ns, true, -1)
}

// EvictReplicaAt marks already-resident entries for replicaID as evicted at time at.
func (s *Store) EvictReplicaAt(at time.Time, replicaID string) int {
	return s.EvictAt(at, Namespace{ReplicaID: replicaID})
}

// EvictReplica marks already-resident entries for replicaID as evicted at time at.
func (s *Store) EvictReplica(replicaID string, at time.Time) int {
	return s.EvictReplicaAt(at, replicaID)
}

// EvictPrefix marks already-resident entries matching ns with PrefixTokens == prefixTokens
// as evicted at time at.
func (s *Store) EvictPrefix(ns Namespace, prefixTokens int, at time.Time) int {
	return s.evictFiltered(at, ns, false, prefixTokens)
}

func (s *Store) evictFiltered(at time.Time, ns Namespace, includeFuture bool, prefixTokens int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for _, byDigest := range s.entries {
		for _, list := range byDigest {
			for _, e := range list {
				if e.Evicted {
					continue
				}
				if !includeFuture && e.PublishedAt.After(at) {
					continue
				}
				if prefixTokens >= 0 && e.PrefixTokens != prefixTokens {
					continue
				}
				if namespaceMatches(e.Namespace, ns) {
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
