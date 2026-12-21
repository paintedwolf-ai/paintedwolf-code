package declindex

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// racyStatWindow bounds how close a file's latest metadata timestamp can be to
// scan time before a same-tick in-place replacement could collide with the
// recorded revision key (for example on Linux's coarse kernel clock ticks).
const racyStatWindow = 250 * time.Millisecond

type racyKey struct {
	storeFile string
	path      string
}

type racyEntry struct {
	revisionKey string
	digest      [32]byte
}

// racyDigestCache remembers content digests for files indexed while their
// metadata timestamp was still within racyStatWindow. Entries are cleared once
// a file ages past the window or is tombstoned/retired.
type racyDigestCache struct {
	mu      sync.Mutex
	entries map[racyKey]racyEntry
}

func isRacyStamp(stamp FileStamp, nowNano int64) bool {
	latest := max(stamp.Changed, stamp.Modified)
	if latest == 0 {
		return true
	}
	return nowNano-latest < int64(racyStatWindow)
}

func (c *racyDigestCache) record(storeFile string, updates []fileUpdate) {
	if c == nil || len(updates) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, u := range updates {
		k := racyKey{storeFile: storeFile, path: u.path}
		if u.racyDigest != nil {
			if c.entries == nil {
				c.entries = make(map[racyKey]racyEntry)
			}
			c.entries[k] = racyEntry{revisionKey: u.revisionKey, digest: *u.racyDigest}
		} else if c.entries != nil {
			delete(c.entries, k)
		}
	}
}

func (c *racyDigestCache) deletePaths(storeFile string, paths []string) {
	if c == nil || len(paths) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		return
	}
	for _, p := range paths {
		delete(c.entries, racyKey{storeFile: storeFile, path: p})
	}
}

func (c *racyDigestCache) clearStore(storeFile string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.entries {
		if k.storeFile == storeFile {
			delete(c.entries, k)
		}
	}
}

func (c *racyDigestCache) lookup(storeFile, relPath, revisionKey string) ([32]byte, bool) {
	if c == nil {
		return [32]byte{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[racyKey{storeFile: storeFile, path: relPath}]
	if !ok || entry.revisionKey != revisionKey {
		return [32]byte{}, false
	}
	return entry.digest, true
}

func (c *racyDigestCache) clearPath(storeFile, relPath, revisionKey string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	k := racyKey{storeFile: storeFile, path: relPath}
	if entry, ok := c.entries[k]; ok && entry.revisionKey == revisionKey {
		delete(c.entries, k)
	}
}

func fileMatchesRacyDigest(osRoot *os.Root, opener *rootFileOpener, relPath string, expected [32]byte, maxBytes int64) bool {
	fsPath := filepath.FromSlash(relPath)
	file, err := openRegularInRoot(osRoot, opener, fsPath)
	if err != nil {
		return false
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	data, err := readFileBounded(file, info.Size(), maxBytes)
	if err != nil || int64(len(data)) > maxBytes {
		return false
	}
	return sha256.Sum256(data) == expected
}
