package sourcetree

import (
	"context"
	"path"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
)

type liveView struct {
	wake        chan struct{}
	directories map[Address]time.Time
	// dirty names the directories to observe again; true reads the disk even
	// when no file event reported a change.
	dirty       map[Address]bool
	unsubscribe []func()

	// following is held while folders are followed, never while View.mu is.
	following sync.Mutex
	panes     map[string]*paneFolders
}

func (v *View) startLive() {
	v.live.wake = make(chan struct{}, 1)
	v.live.directories = make(map[Address]time.Time)
	v.live.dirty = make(map[Address]bool)
	v.live.panes = make(map[string]*paneFolders)
	for _, root := range v.rootOrder {
		if root.OnDemand {
			continue
		}
		v.live.directories[Address{Root: root.ID, Path: "."}] = time.Now()
		v.live.unsubscribe = append(v.live.unsubscribe, v.catalog.Directories.SubscribeNavigation(root.Root, v.wakeLive))
	}
	v.live.unsubscribe = append(v.live.unsubscribe, repochange.RegisterObserver(v.repositoryChanged))
	v.workers.Add(1)
	go v.runLive()
}
func (v *View) wakeLive() {
	select {
	case v.live.wake <- struct{}{}:
	default:
	}
}
func (v *View) repositoryChanged(_ context.Context, event repochange.Event) {
	if event.Kind == repochange.IndexChanged {
		return
	}
	v.mu.Lock()
	if v.closed {
		v.mu.Unlock()
		return
	}
	for address, seen := range v.live.directories {
		root := v.roots[address.Root]
		if root.Path != event.ProjectDir || address.Path != "." && time.Since(seen) > time.Minute {
			continue
		}
		affected := len(event.Paths) == 0
		for _, changed := range event.Paths {
			if path.Dir(changed) == address.Path || under(address.Path, changed) {
				affected = true
				break
			}
		}
		if affected && !v.live.dirty[address] {
			v.live.dirty[address] = false
		}
	}
	v.mu.Unlock()
	v.wakeLive()
}
func (v *View) runLive() {
	defer v.workers.Done()
	defer func() {
		for _, unsubscribe := range v.live.unsubscribe {
			unsubscribe()
		}
	}()
	for {
		select {
		case <-v.ctx.Done():
			return
		case <-v.live.wake:
		}
		timer := time.NewTimer(250 * time.Millisecond)
		select {
		case <-v.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		v.refollow()
		v.mu.Lock()
		if v.closed {
			v.mu.Unlock()
			return
		}
		workerLoads := v.workerLoadsLocked()
		for address, relist := range v.live.dirty {
			if len(v.loading)+workerLoads >= 8 {
				break
			}
			if _, ok := v.roots[address.Root]; !ok {
				delete(v.live.dirty, address)
				continue
			}
			// The read under way may have passed the change already; queue a follow-up relist.
			if _, reading := v.loading[address]; reading {
				if relist {
					v.relistPending[address] = true
				}
				continue
			}
			v.loadLocked(v.roots[address.Root].Root, address.Path, relist)
			delete(v.live.dirty, address)
		}
		if len(v.live.dirty) > 0 {
			v.wakeLive()
		}
		v.mu.Unlock()
		v.refreshBoundaries(v.ctx)
		if v.notify != nil {
			v.notify()
		}
	}
}
