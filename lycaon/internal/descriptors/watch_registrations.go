package descriptors

import (
	"runtime"
	"sync"
)

const MaxWatchDirectories = 4096
const MaxWatchDirectoryEntries = 64

func DirectoryCostCeiling() int { return DirectoryCost(MaxWatchDirectoryEntries) }

// WatchRegistrations bounds kernel registration bookkeeping even on inotify,
// where registrations share one fd. kqueue/Windows also reserve physical slots.
type WatchRegistrations struct {
	mu        sync.Mutex
	remaining int
	lease     *Lease
}

func NewWatchRegistrations(total int) *WatchRegistrations {
	return &WatchRegistrations{remaining: max(0, total)}
}
func (b *WatchRegistrations) Take(n int) bool {
	if b == nil || n == 0 {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if n < 0 || n > b.remaining {
		return false
	}
	if WatchEntryDescriptors || runtime.GOOS == "windows" {
		c := Process()
		c.mu.Lock()
		if !c.reserveLocked(Watch, n) {
			c.mu.Unlock()
			return false
		}
		if b.lease == nil {
			b.lease = &Lease{owner: c, class: Watch}
		}
		b.lease.slots += n
		c.mu.Unlock()
	}
	b.remaining -= n
	return true
}
func (b *WatchRegistrations) Give(n int) {
	if b == nil || n <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.lease != nil {
		c := b.lease.owner
		c.mu.Lock()
		units := min(n, b.lease.slots)
		c.returnLocked(Watch, units)
		b.lease.slots -= units
		if b.lease.slots == 0 {
			b.lease.closed = true
			b.lease = nil
		}
		c.mu.Unlock()
	}

	b.remaining += n
}
