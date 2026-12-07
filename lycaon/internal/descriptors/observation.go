package descriptors

import "os"

// Observation records the process handle census and capacity at one instant.
type Observation struct {
	limit      int
	nativeSoft uint64
	nativeHard uint64
	Count      int
	Available  bool
	ids        map[uintptr]struct{}
	ByFDClass  [fdClassCount]int
}

func confirmOpen() bool {
	file, err := os.Open(os.DevNull)
	if err != nil {
		return false
	}
	return file.Close() == nil
}

// Attach records an actual open slot. Opaque native allocations stay in the
// sample's unmanaged residual. The caller retains exclusive close ownership.
func (l *Lease) Attach(id uintptr) {
	if l == nil {
		return
	}
	c := l.owner
	c.mu.Lock()
	defer c.mu.Unlock()
	if l.closed || len(l.ids) >= l.slots {
		return
	}
	if _, exists := c.known[id]; exists {
		return
	}
	c.known[id] = l
	l.ids = append(l.ids, id)
}

// BeforeClose forgets identities before a kernel slot can be reused. The
// reservation remains in force until the actual close returns.
func (l *Lease) BeforeClose() {
	if l == nil {
		return
	}
	c := l.owner
	c.mu.Lock()
	defer c.mu.Unlock()
	l.forgetLocked()
}
func (l *Lease) forgetLocked() {
	for _, id := range l.ids {
		delete(l.owner.known, id)
	}
	l.ids = nil
}
