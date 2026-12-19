package scratch

import (
	"os"
	"sync"
)

const (
	defaultMaxStatCacheSessions          = 64
	defaultMaxStatCacheEntriesPerSession = 256
)

// StatFingerprint captures the metadata identity of a verified read-only file,
// including inode, size, mode, mtime, and ctime so in-place tampers that
// preserve mtime and size still invalidate the cache.
type StatFingerprint struct {
	Dev       uint64
	Ino       uint64
	Size      int64
	Mode      os.FileMode
	MtimeSec  int64
	MtimeNsec int64
	CtimeSec  int64
	CtimeNsec int64
}

// BoundedStatCache stores verified file fingerprints per session with strict
// session and per-session entry bounds so cache memory cannot grow unboundedly.
type BoundedStatCache struct {
	maxSessions int
	maxPerSess  int

	mu       sync.RWMutex
	sessions map[string]*sessionStatEntries
	order    []string
}

type sessionStatEntries struct {
	entries map[string]cachedStatEntry
	order   []string
}

type cachedStatEntry struct {
	fp       StatFingerprint
	identity string
}

// NewBoundedStatCache creates a bounded stat cache with default ceilings.
func NewBoundedStatCache() *BoundedStatCache {
	return NewBoundedStatCacheWithLimits(defaultMaxStatCacheSessions, defaultMaxStatCacheEntriesPerSession)
}

// NewBoundedStatCacheWithLimits creates a bounded stat cache with explicit limits.
func NewBoundedStatCacheWithLimits(maxSessions, maxPerSession int) *BoundedStatCache {
	if maxSessions <= 0 {
		maxSessions = defaultMaxStatCacheSessions
	}
	if maxPerSession <= 0 {
		maxPerSession = defaultMaxStatCacheEntriesPerSession
	}
	return &BoundedStatCache{
		maxSessions: maxSessions,
		maxPerSess:  maxPerSession,
		sessions:    make(map[string]*sessionStatEntries),
	}
}

// Matches reports whether info matches a previously verified fingerprint and
// identity for (sessionID, relPath). Returns false conservatively when a
// trustworthy fingerprint (including ctime) cannot be extracted.
func (c *BoundedStatCache) Matches(sessionID, relPath, identity string, info os.FileInfo) bool {
	if c == nil || identity == "" {
		return false
	}
	fp, ok := StatFingerprintFromInfo(info)
	if !ok {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	sess := c.sessions[sessionID]
	if sess == nil {
		return false
	}
	entry, exists := sess.entries[relPath]
	return exists && entry.identity == identity && entry.fp == fp
}

// Record stores a verified fingerprint for (sessionID, relPath, identity).
func (c *BoundedStatCache) Record(sessionID, relPath, identity string, info os.FileInfo) {
	if c == nil || identity == "" {
		return
	}
	fp, ok := StatFingerprintFromInfo(info)
	if !ok {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	sess := c.sessions[sessionID]
	if sess == nil {
		for len(c.sessions) >= c.maxSessions && len(c.order) > 0 {
			oldest := c.order[0]
			c.order = c.order[1:]
			delete(c.sessions, oldest)
		}
		sess = &sessionStatEntries{entries: make(map[string]cachedStatEntry)}
		c.sessions[sessionID] = sess
		c.order = append(c.order, sessionID)
	}
	if _, exists := sess.entries[relPath]; !exists {
		for len(sess.entries) >= c.maxPerSess && len(sess.order) > 0 {
			oldestRel := sess.order[0]
			sess.order = sess.order[1:]
			delete(sess.entries, oldestRel)
		}
		sess.order = append(sess.order, relPath)
	}
	sess.entries[relPath] = cachedStatEntry{fp: fp, identity: identity}
}

// Delete removes one cached entry for (sessionID, relPath).
func (c *BoundedStatCache) Delete(sessionID, relPath string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if sess := c.sessions[sessionID]; sess != nil {
		delete(sess.entries, relPath)
	}
}

// ForgetSession retires all cached entries for sessionID.
func (c *BoundedStatCache) ForgetSession(sessionID string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.sessions, sessionID)
}

// SessionCount returns the number of sessions currently tracked (for testing bounds).
func (c *BoundedStatCache) SessionCount() int {
	if c == nil {
		return 0
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.sessions)
}
