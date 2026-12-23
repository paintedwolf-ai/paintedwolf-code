package navcapture

import "container/list"

// retention is what one build, subscriber or read holds of the shared byte
// budget. It is the only record of that amount: releasing gives back exactly
// what was granted, and a released retention grants nothing more, so work that
// is still running when its holder ends cannot charge bytes nobody returns.
// CaptureIndex.mu guards its fields.
type retention struct {
	index    *CaptureIndex
	held     int64
	released bool
}

func (idx *CaptureIndex) newRetention() *retention { return &retention{index: idx} }

// grow charges delta more bytes, or nothing when they do not fit or the holder
// has ended.
func (r *retention) grow(delta int64) bool {
	r.index.mu.Lock()
	defer r.index.mu.Unlock()
	return r.growLocked(delta)
}

func (r *retention) growLocked(delta int64) bool {
	idx := r.index
	// Active bytes are not evictable, so a request they leave no room for
	// must not cost the cache anything.
	if r.released || delta < 0 || idx.activeBytes+delta > idx.maxBytes {
		return false
	}
	idx.activeBytes += delta
	r.held += delta
	idx.evictOverBudgetLocked()
	idx.observePeakLocked()
	return true
}

// release returns everything held. Later calls return nothing.
func (r *retention) release() {
	r.index.mu.Lock()
	defer r.index.mu.Unlock()
	r.index.activeBytes -= r.held
	r.held, r.released = 0, true
}

func (idx *CaptureIndex) evictOverBudgetLocked() {
	for idx.order.Len() > idx.maxEntries || idx.bytes+idx.activeBytes > idx.maxBytes {
		oldest := idx.order.Back()
		if oldest == nil {
			return
		}
		idx.dropEntryLocked(oldest)
		idx.evictions++
	}
}

func (idx *CaptureIndex) dropEntryLocked(elem *list.Element) {
	entry := elem.Value.(*captureCacheEntry)
	delete(idx.entries, entry.key)
	idx.order.Remove(elem)
	idx.bytes -= entry.bytes
}

func (idx *CaptureIndex) observePeakLocked() {
	idx.peakBytes = max(idx.peakBytes, idx.bytes+idx.activeBytes)
}

// storeLocked caches one capture, evicting older ones to make room. A capture
// that active work leaves no room for is not cached.
func (idx *CaptureIndex) storeLocked(key captureCacheKey, capture FileCapture, weight int64) {
	if existing := idx.entries[key]; existing != nil {
		idx.dropEntryLocked(existing)
	}
	if idx.activeBytes+weight > idx.maxBytes {
		return
	}
	idx.entries[key] = idx.order.PushFront(&captureCacheEntry{key: key, capture: capture, bytes: weight})
	idx.bytes += weight
	idx.evictOverBudgetLocked()
	idx.observePeakLocked()
}
