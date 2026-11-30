package promptstate

import (
	"context"
	"sync"

	"golang.org/x/sync/semaphore"
)

// MutexRegistry holds one reference-counted mutex per id, dropped when the
// last holder releases it.
type MutexRegistry struct {
	mu      sync.Mutex
	entries map[string]*mutexEntry
}

type mutexEntry struct {
	gate *semaphore.Weighted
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
		entry = &mutexEntry{gate: semaphore.NewWeighted(1)}
		r.entries[id] = entry
	}
	entry.refs++
	return &Lock{registry: r, id: id, entry: entry}
}

func (m *Lock) Lock() {
	_ = m.entry.gate.Acquire(context.Background(), 1)
}

// LockContext releases this reference if the context ends before acquisition.
func (m *Lock) LockContext(ctx context.Context) error {
	if err := m.entry.gate.Acquire(ctx, 1); err != nil {
		m.release()
		return err
	}
	return nil
}

func (m *Lock) TryLock() bool {
	if m.entry.gate.TryAcquire(1) {
		return true
	}
	m.release()
	return false
}

func (m *Lock) Unlock() {
	m.entry.gate.Release(1)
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
