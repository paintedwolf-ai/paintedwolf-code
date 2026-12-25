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
