package scratchexport

import (
	"context"
	"path/filepath"
	"sync"

	"github.com/lycaon/lycaon/internal/fspath"
)

// folderLock admits one export at a time to a scratch folder, so the free space
// an export measures is still free when its file becomes visible.
type folderLock struct {
	slot  chan struct{}
	users int
}

var folderLocks = struct {
	sync.Mutex
	byRoot map[string]*folderLock
}{byRoot: map[string]*folderLock{}}

// lockFolder waits for scratchRoot until ctx ends. A caller that stopped
// waiting has started nothing and records nothing.
func lockFolder(ctx context.Context, scratchRoot string) (func(), error) {
	key := filepath.Clean(fspath.CanonicalPath(scratchRoot))
	folderLocks.Lock()
	lock := folderLocks.byRoot[key]
	if lock == nil {
		lock = &folderLock{slot: make(chan struct{}, 1)}
		folderLocks.byRoot[key] = lock
	}
	lock.users++
	folderLocks.Unlock()

	leave := func() {
		folderLocks.Lock()
		defer folderLocks.Unlock()
		lock.users--
		if lock.users == 0 {
			delete(folderLocks.byRoot, key)
		}
	}
	release := func() {
		<-lock.slot
		leave()
	}
	select {
	case lock.slot <- struct{}{}:
		return release, nil
	default:
	}
	select {
	case lock.slot <- struct{}{}:
		return release, nil
	case <-ctx.Done():
		leave()
		return nil, ctx.Err()
	}
}
