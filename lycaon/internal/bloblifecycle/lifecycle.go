// Package bloblifecycle orders the deletion of retained objects and folders against publication and
// backup.
package bloblifecycle

import (
	"path/filepath"
	"sync"

	"github.com/lycaon/lycaon/internal/fspath"
)

// lifecycle holds the two locks of one data root. Nothing can wait to hold bodies alone, so a
// publication inside another one never waits behind somebody who waits for the first. A removal
// waits for folders, so whoever holds them, or reclaims, must not ask for them.
type lifecycle struct {
	bodies  sync.RWMutex
	folders sync.RWMutex
}

var lifecycles [64]lifecycle

// forDevice coordinates stores under the same data root.
func forDevice(dataDir string) *lifecycle {
	if abs, err := filepath.Abs(dataDir); err == nil {
		dataDir = abs
	}
	var key uint64
	for _, c := range []byte(fspath.CanonicalPath(dataDir)) {
		key = key*33 + uint64(c)
	}
	return &lifecycles[key%uint64(len(lifecycles))]
}

// AcquirePublication keeps stored bodies from being reclaimed until the reference to them is
// committed. It is taken before the database write lock.
func AcquirePublication(dataDir string) (release func()) {
	l := forDevice(dataDir)
	l.bodies.RLock()
	return l.bodies.RUnlock
}

// TryReclaim excludes every publication while stored bodies are deleted. It reports false instead
// of waiting while one is under way, and the caller leaves the work to its next pass.
func TryReclaim(dataDir string) (release func(), ok bool) {
	l := forDevice(dataDir)
	if !l.bodies.TryLock() {
		return nil, false
	}
	return l.bodies.Unlock, true
}

// Folders orders the move or removal of a whole folder, and the collection of retained Git objects,
// against the archives that read them. No publication refers to what is removed: the folders are
// those of deleted projects, drafts and chats, and a worker's checkpoints are stored beside them
// under worker-recovery or worker-branches, never inside. Whoever holds it may begin a database
// transaction, so nobody asks for it inside one.
func Folders(dataDir string) *sync.RWMutex { return &forDevice(dataDir).folders }
