package repochange

import (
	"os"
	"strings"
)

type watchConsumers uint8

const (
	watchConsumerCatalog watchConsumers = 1 << iota
	watchConsumerRef
)

func (w *worktreeWatcher) consumersOfLocked(path string) watchConsumers {
	if owners, ok := w.watchOwners[path]; ok {
		return owners
	}
	if _, ok := w.watched[path]; ok {
		return watchConsumerCatalog
	}
	return 0
}

func (w *worktreeWatcher) isWatchedBy(path string, consumer watchConsumers) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, ok := w.watched[path]
	return ok && w.consumersOfLocked(path)&consumer != 0
}

// releaseSubtreeFor clears one consumer's ownership on path and its
// descendants, removing a physical watch only when its last consumer leaves.
func (w *worktreeWatcher) releaseSubtreeFor(path string, consumer watchConsumers) {
	w.mu.Lock()
	defer w.mu.Unlock()
	prefix := path + string(os.PathSeparator)
	w.releaseLocked(consumer, func(watched string) bool {
		return watched == path || strings.HasPrefix(watched, prefix)
	})
}

func (w *worktreeWatcher) releaseLocked(consumer watchConsumers, match func(string) bool) {
	for watched, cost := range w.watched {
		if !match(watched) {
			continue
		}
		owners := w.consumersOfLocked(watched) &^ consumer
		if owners == 0 {
			w.removeWatchLocked(watched, cost)
			continue
		}
		if w.watchOwners == nil {
			w.watchOwners = map[string]watchConsumers{}
		}
		w.watchOwners[watched] = owners
	}
}
