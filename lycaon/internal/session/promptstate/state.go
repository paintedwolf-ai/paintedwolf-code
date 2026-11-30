package promptstate

import (
	"context"
	"sync"
)

// MutexRegistry holds one reference-counted mutex per id, dropped when the
// last holder releases it.
type MutexRegistry struct {
	mu      sync.Mutex
	entries map[string]*mutexEntry
}

type mutexEntry struct {
	gate chan struct{}
	refs int
}

type Lock struct {
	registry *MutexRegistry
	id       string
	entry    *mutexEntry
	released bool
}

// Acquire references id's mutex; the caller locks or try-locks it.
func (r *MutexRegistry) Acquire(id string) *Lock {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.entries == nil {
		r.entries = make(map[string]*mutexEntry)
	}
	entry := r.entries[id]
	if entry == nil {
		entry = &mutexEntry{gate: make(chan struct{}, 1)}
		r.entries[id] = entry
	}
	entry.refs++
	return &Lock{registry: r, id: id, entry: entry}
}

func (m *Lock) Lock() {
	m.entry.gate <- struct{}{}
}

// LockContext releases this reference if the context ends before acquisition.
func (m *Lock) LockContext(ctx context.Context) error {
	select {
	case <-ctx.Done():
	case m.entry.gate <- struct{}{}:
		if ctx.Err() == nil {
			return nil
		}
		<-m.entry.gate
	}
	m.release()
	return ctx.Err()
}

func (m *Lock) TryLock() bool {
	select {
	case m.entry.gate <- struct{}{}:
		return true
	default:
		m.release()
		return false
	}
}

func (m *Lock) Unlock() {
	select {
	case <-m.entry.gate:
	default:
		panic("prompt lock released without acquisition")
	}
	m.release()
}

func (m *Lock) release() {
	if m.released {
		return
	}
	m.released = true
	r := m.registry
	r.mu.Lock()
	defer r.mu.Unlock()
	m.entry.refs--
	if m.entry.refs == 0 && r.entries[m.id] == m.entry {
		delete(r.entries, m.id)
	}
}
