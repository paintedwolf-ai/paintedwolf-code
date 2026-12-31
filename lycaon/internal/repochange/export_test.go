package repochange

import "context"

// FlushForTest synchronously drains pending timers.
func (d *debouncer) FlushForTest(ctx context.Context) {
	d.flush(ctx)
}

// ResetDebouncerForTest drains the global debouncer.
func ResetDebouncerForTest(ctx context.Context) {
	processWatchers().debounce.FlushForTest(ctx)
}

// RefReportPendingForTest reports whether a ref change of root waits for its timer.
func RefReportPendingForTest(root string) bool {
	r := processWatchers()
	r.mu.Lock()
	w := r.byDir[canonicalDir(root)]
	r.mu.Unlock()
	w.refs.mu.Lock()
	defer w.refs.mu.Unlock()
	return w.refs.timer != nil
}
