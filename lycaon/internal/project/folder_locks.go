package project

import (
	"sync"
	"sync/atomic"
	"time"
)

// folderLocks orders folder changes and chat database publication within one
// project. Projects never wait for each other, and nothing under a lock touches
// an attached folder, so one that stops answering cannot stop a change.
type folderLocks struct {
	mu       sync.Mutex
	projects map[string]*folderLock // kept, so a change count never restarts
}

type folderLock struct {
	sync.Mutex
	changes         atomic.Uint64 // committed folder changes; advanced under the lock
	lastPromotionAt time.Time     // monotonic timestamp so successive promotions get distinct IDs
}

func (l *folderLocks) project(id string) *folderLock {
	l.mu.Lock()
	defer l.mu.Unlock()
	lock := l.projects[id]
	if lock == nil {
		if l.projects == nil {
			l.projects = make(map[string]*folderLock)
		}
		lock = new(folderLock)
		l.projects[id] = lock
	}
	return lock
}

// acquire locks one project's folders.
func (l *folderLocks) acquire(id string) *folderLock {
	lock := l.project(id)
	lock.Lock()
	return lock
}

// acquireAll locks the folders of several projects. ids must be sorted, so two
// callers never wait for each other.
func (l *folderLocks) acquireAll(ids []string) (release func()) {
	locks := make([]*folderLock, len(ids))
	for i, id := range ids {
		locks[i] = l.acquire(id)
	}
	return func() {
		for _, lock := range locks {
			lock.Unlock()
		}
	}
}
