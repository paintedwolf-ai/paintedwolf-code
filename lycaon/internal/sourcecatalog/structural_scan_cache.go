package sourcecatalog

import (
	"errors"
	"github.com/lycaon/lycaon/internal/descriptors"
	"os"
	"path/filepath"
	"sync"
)

type structuralScanDirectoryCache struct {
	mu        sync.Mutex
	limit     int
	root      *os.File
	rootLease *descriptors.Lease
	entries   map[string]*structuralScanDirectoryCacheEntry
	order     []string
}

type structuralScanDirectoryCacheEntry struct {
	file    *os.File
	lease   *descriptors.Lease
	users   int
	evicted bool
}

func newStructuralScanDirectoryCache(root *os.Root, limit int) *structuralScanDirectoryCache {
	cache := &structuralScanDirectoryCache{limit: limit, entries: make(map[string]*structuralScanDirectoryCacheEntry)}
	if limit <= 0 || !structuralScanDirectoryCacheSupported() {
		cache.limit = 0
		return cache
	}
	lease, ok := descriptors.Process().TryAcquire(descriptors.Scan, 1)
	if !ok {
		cache.limit = 0
		return cache
	}
	rootFile, err := openStructuralScanCacheRootFile(root)
	if err != nil {
		lease.Release()
		cache.limit = 0
		return cache
	}
	lease.Attach(rootFile.Fd())
	cache.root = rootFile
	cache.rootLease = lease
	return cache
}

func openStructuralScanCachedDirectory(dir string, cache *structuralScanDirectoryCache) (*os.File, error) {
	if cache == nil || cache.root == nil || dir == "." {
		return nil, nil
	}
	parent := normalizeDir(filepath.ToSlash(filepath.Dir(dir)))
	base := filepath.Base(dir)
	return cache.openChild(parent, base)
}

func (c *structuralScanDirectoryCache) openChild(parent, base string) (*os.File, error) {
	entry := c.acquire(parent)
	if entry == nil {
		return nil, nil
	}
	defer c.release(entry)
	file, err := openStructuralScanChildDirectoryFile(entry.file, base)
	if errors.Is(err, errStructuralScanDirectoryCacheUnsupported) {
		return nil, nil
	}
	if err != nil {
		c.remove(parent)
		return nil, nil
	}
	dir := normalizeDir(filepath.ToSlash(filepath.Join(parent, base)))
	current, err := structuralScanPathMatchesOpenDirectory(c.root, dir, file)
	if err != nil || !current {
		_ = file.Close()
		c.remove(parent)
		return nil, nil
	}
	return file, nil
}

func (c *structuralScanDirectoryCache) acquire(dir string) *structuralScanDirectoryCacheEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[dir]
	if entry == nil || entry.evicted {
		return nil
	}
	entry.users++
	return entry
}

func (c *structuralScanDirectoryCache) release(entry *structuralScanDirectoryCacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry.users--
	if entry.users == 0 && entry.evicted {
		entry.lease.BeforeClose()
		_ = entry.file.Close()
		entry.lease.Release()
	}
}

func (c *structuralScanDirectoryCache) remember(dir string, file *os.File) {
	if c == nil || c.root == nil || c.limit <= 0 || file == nil {
		return
	}
	c.mu.Lock()
	if len(c.order) >= c.limit {
		c.evictOldestLocked()
	}
	c.mu.Unlock()
	lease, ok := descriptors.Process().TryAcquire(descriptors.Scan, 1)
	if !ok {
		c.mu.Lock()
		c.evictOldestLocked()
		c.mu.Unlock()
		lease, ok = descriptors.Process().TryAcquire(descriptors.Scan, 1)
		if !ok {
			return
		}
	}
	copyFile, err := duplicateStructuralScanDirectoryFile(file)
	if err != nil {
		lease.Release()
		return
	}
	lease.Attach(copyFile.Fd())
	entry := &structuralScanDirectoryCacheEntry{file: copyFile, lease: lease}
	c.mu.Lock()
	defer c.mu.Unlock()
	if previous := c.entries[dir]; previous != nil {
		c.evictLocked(dir, previous)
	} else {
		c.order = append(c.order, dir)
	}
	c.entries[dir] = entry
	for len(c.order) > c.limit {
		c.evictOldestLocked()
	}
}

func (c *structuralScanDirectoryCache) evictOldestLocked() {
	if len(c.order) == 0 {
		return
	}
	oldest := c.order[0]
	c.order = append(c.order[:0], c.order[1:]...)
	if entry := c.entries[oldest]; entry != nil {
		c.evictLocked(oldest, entry)
	}
}

func (c *structuralScanDirectoryCache) remove(dir string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[dir]
	if entry == nil {
		return
	}
	c.evictLocked(dir, entry)
	for i, cached := range c.order {
		if cached == dir {
			c.order = append(c.order[:i], c.order[i+1:]...)
			return
		}
	}
}

func (c *structuralScanDirectoryCache) evictLocked(dir string, entry *structuralScanDirectoryCacheEntry) {
	delete(c.entries, dir)
	if entry.evicted {
		return
	}
	entry.evicted = true
	if entry.users == 0 {
		entry.lease.BeforeClose()
		_ = entry.file.Close()
		entry.lease.Release()
	}
}

func (c *structuralScanDirectoryCache) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for dir, entry := range c.entries {
		c.evictLocked(dir, entry)
	}
	c.entries = nil
	c.order = nil
	if c.root != nil {
		c.rootLease.BeforeClose()
		_ = c.root.Close()
		c.root = nil
		c.rootLease.Release()
	}
}
