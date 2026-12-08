// Package workcount holds the engine's monotonic counts of work started, by
// family and then by name or label value. Callers compare two snapshots to
// count the work between them.
package workcount

import (
	"sync"
	"sync/atomic"
)

// Family is a set of monotonic counts keyed by a counter name or a label value.
type Family struct {
	counts sync.Map // string -> *atomic.Int64
}

var families sync.Map // string -> *Family

// For returns the process-wide family with this name.
func For(name string) *Family {
	if f, ok := families.Load(name); ok {
		return f.(*Family)
	}
	f, _ := families.LoadOrStore(name, &Family{})
	return f.(*Family)
}

// Inc adds one to key.
func (f *Family) Inc(key string) { f.Add(key, 1) }

// Add adds n to key; n must not be negative.
func (f *Family) Add(key string, n int64) {
	if n < 0 {
		panic("workcount: negative increment")
	}
	f.counter(key).Add(n)
}

// Count reads key; an unused key counts zero.
func (f *Family) Count(key string) int64 {
	if c, ok := f.counts.Load(key); ok {
		return c.(*atomic.Int64).Load()
	}
	return 0
}

func (f *Family) counter(key string) *atomic.Int64 {
	if c, ok := f.counts.Load(key); ok {
		return c.(*atomic.Int64)
	}
	c, _ := f.counts.LoadOrStore(key, new(atomic.Int64))
	return c.(*atomic.Int64)
}

// Snapshot copies every family that has counted something.
func Snapshot() map[string]map[string]int64 {
	out := make(map[string]map[string]int64)
	families.Range(func(name, value any) bool {
		counts := make(map[string]int64)
		value.(*Family).counts.Range(func(key, c any) bool {
			counts[key.(string)] = c.(*atomic.Int64).Load()
			return true
		})
		if len(counts) > 0 {
			out[name.(string)] = counts
		}
		return true
	})
	return out
}
