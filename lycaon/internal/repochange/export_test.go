package repochange

import (
	"context"
	"path/filepath"
)

// FlushForTest synchronously drains pending timers.
func (d *debouncer) FlushForTest(ctx context.Context) {
	d.flush(ctx)
}

// ResetDebouncerForTest drains the global debouncer.
func ResetDebouncerForTest(ctx context.Context) {
	processWatchers().debounce.FlushForTest(ctx)
}

// RefMovesScheduledForTest counts the HeadMoved deliveries root's watcher has
// scheduled. Each one is delivered after the ref debounce unless the watcher closes.
func RefMovesScheduledForTest(root string) uint64 {
	r := processWatchers()
	key, err := filepath.Abs(root)
	if err != nil {
		return 0
	}
	r.mu.Lock()
	w := r.byDir[key]
	r.mu.Unlock()
	if w == nil {
		return 0
	}
	w.refs.mu.Lock()
	defer w.refs.mu.Unlock()
	return w.refs.sequence
}
