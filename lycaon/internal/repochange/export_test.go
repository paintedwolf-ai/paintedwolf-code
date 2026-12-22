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
