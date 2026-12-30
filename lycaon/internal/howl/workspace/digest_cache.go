package workspace

import (
	"container/list"
	"context"
	"sync"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// FileDigest retains one file's disk observation and content identity for reuse
// across commands in the same session. It holds no file text, draft, or listing.
type FileDigest struct {
	Observation fspath.FileObservation
	Settled     bool
	Digest      string
	Lang        string
	Size        int64
}

type digestKey struct {
	rootID string
	path   string
}

type digestEntry struct {
	key     digestKey
	value   FileDigest
	release func()
}

// DigestCache keeps observed file digests bounded by the shared retained budget.
type DigestCache struct {
	mu     sync.Mutex
	lru    list.List
	byKey  map[digestKey]*list.Element
	budget relation.Budget
	closed bool
}

// NewDigestCache returns a digest cache charged to budget.
func NewDigestCache(budget relation.Budget) *DigestCache {
	return &DigestCache{
		byKey:  make(map[digestKey]*list.Element),
		budget: budget,
	}
}

// Get returns the retained digest for path under rootID, if any.
func (c *DigestCache) Get(rootID, path string) (FileDigest, bool) {
	if c == nil {
		return FileDigest{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return FileDigest{}, false
	}
	elem := c.byKey[digestKey{rootID: rootID, path: path}]
	if elem == nil {
		return FileDigest{}, false
	}
	c.lru.MoveToFront(elem)
	return elem.Value.(*digestEntry).value, true
}

// Put records value for path under rootID, evicting older entries if needed to
// stay within the retained budget.
func (c *DigestCache) Put(ctx context.Context, rootID, path string, value FileDigest) {
	if c == nil || (ctx != nil && ctx.Err() != nil) {
		return
	}
	key := digestKey{rootID: rootID, path: path}
	cost := digestEntryBytes(key, value)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.deleteLocked(key)
	release := func() {}
	if c.budget != nil {
		var err error
		for {
			release, err = c.budget.Reserve(ctx, rootID, cost)
			if err == nil {
				break
			}
			if !c.evictOldestLocked() {
				return
			}
		}
	}
	elem := c.lru.PushFront(&digestEntry{key: key, value: value, release: release})
	c.byKey[key] = elem
}

// Delete removes any retained digest for path under rootID.
func (c *DigestCache) Delete(rootID, path string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleteLocked(digestKey{rootID: rootID, path: path})
}

// Close releases all retained entries and rejects future writes.
func (c *DigestCache) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	for elem := c.lru.Front(); elem != nil; elem = elem.Next() {
		item := elem.Value.(*digestEntry)
		if item.release != nil {
			item.release()
		}
	}
	c.lru.Init()
	clear(c.byKey)
}

func (c *DigestCache) deleteLocked(key digestKey) {
	elem := c.byKey[key]
	if elem == nil {
		return
	}
	delete(c.byKey, key)
	c.lru.Remove(elem)
	item := elem.Value.(*digestEntry)
	if item.release != nil {
		item.release()
	}
}

func (c *DigestCache) evictOldestLocked() bool {
	elem := c.lru.Back()
	if elem == nil {
		return false
	}
	item := elem.Value.(*digestEntry)
	c.deleteLocked(item.key)
	return true
}

func digestEntryBytes(key digestKey, value FileDigest) int64 {
	return int64(len(key.rootID)+len(key.path)+len(value.Digest)+len(value.Lang)) + 160
}
