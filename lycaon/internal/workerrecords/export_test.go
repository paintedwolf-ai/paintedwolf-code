package workerrecords

import "time"

// SetClock replaces the store's clock in tests.
func (s *Store) SetClock(fn func() time.Time) {
	if s != nil && fn != nil {
		s.now = fn
		s.Messages.now = fn
	}
}

// CachedRoundFrameCount reports how many worker round frames reside in cache.
func (s *Store) CachedRoundFrameCount() int {
	if s == nil || s.frameCache == nil {
		return 0
	}
	s.frameCache.mu.Lock()
	defer s.frameCache.mu.Unlock()
	return s.frameCache.lru.Len()
}

// RoundFrameCacheStats reports round-frame cache hits and misses.
func (s *Store) RoundFrameCacheStats() (hits, misses uint64) {
	if s == nil || s.frameCache == nil {
		return 0, 0
	}
	s.frameCache.mu.Lock()
	defer s.frameCache.mu.Unlock()
	return s.frameCache.hits, s.frameCache.misses
}

// SetSnapshotHook installs a test-only callback invoked between read stages
// inside WorkerSnapshot, MessageCounts, Messages.History, and Messages.HistoryBounded.
func (s *Store) SetSnapshotHook(fn func(step string)) {
	if s == nil {
		return
	}
	s.snapshotHook = fn
	if s.Messages != nil {
		s.Messages.snapshotHook = fn
	}
}
