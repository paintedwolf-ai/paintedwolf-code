package tools

import "sync"

// DatabaseLimits collects files that a program's completed database
// statements left out at the resource limit, and whether any omission came
// from a read a path prefix does not narrow.
type DatabaseLimits struct {
	mu       sync.Mutex
	files    int64
	unscoped bool
}

// Add records one completed invocation's omissions. A nil collector or an
// invocation that left no files out is a no-op so later successes neither
// clear nor reassign earlier omissions.
func (d *DatabaseLimits) Add(files int64, unscoped bool) {
	if d == nil || files <= 0 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.files += files
	if unscoped {
		d.unscoped = true
	}
}

// Summary returns the total files left out across the program and whether
// every omission came from a relation a path prefix narrows.
func (d *DatabaseLimits) Summary() (files int64, prefix bool) {
	if d == nil {
		return 0, false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.files, d.files > 0 && !d.unscoped
}
