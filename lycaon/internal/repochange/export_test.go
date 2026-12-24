package repochange

import "context"

// FlushForTest synchronously drains pending timers.
func (d *debouncer) FlushForTest(ctx context.Context) {
	d.flush(ctx)
}

// ResetDebouncerForTest drains the global debouncers.
func ResetDebouncerForTest(ctx context.Context) {
	reg := processWatchers()
	reg.debounce.FlushForTest(ctx)
	if reg.credDebounce != nil {
		reg.credDebounce.FlushForTest(ctx)
	}
}

// RefMovesScheduledForTest counts the HeadMoved deliveries root's watcher has
// scheduled. Each one is delivered after the ref debounce unless the watcher closes.
func RefMovesScheduledForTest(root string) uint64 {
	r := processWatchers()
	r.mu.Lock()
	w := r.byDir[rootKey(root)]
	r.mu.Unlock()
	if w == nil {
		return 0
	}
	w.refs.mu.Lock()
	defer w.refs.mu.Unlock()
	return w.refs.sequence
}
