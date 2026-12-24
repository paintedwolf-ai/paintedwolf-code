// Package watchers lets the owner of a fact announce that it changed.
package watchers

import "sync"

// Set holds the callbacks waiting on one owner. Its zero value is ready to use.
type Set struct {
	mu   sync.Mutex
	next uint64
	fns  map[uint64]func()
}

// Watch registers fn and returns the function that removes it.
func (s *Set) Watch(fn func()) (stop func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fns == nil {
		s.fns = map[uint64]func(){}
	}
	s.next++
	id := s.next
	s.fns[id] = fn
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.fns, id)
	}
}

// Announce runs every callback before it returns. The owner calls it after the
// change is readable and without holding a lock that a reader needs.
func (s *Set) Announce() {
	s.mu.Lock()
	fns := make([]func(), 0, len(s.fns))
	for _, fn := range s.fns {
		fns = append(fns, fn)
	}
	s.mu.Unlock()
	for _, fn := range fns {
		fn()
	}
}
