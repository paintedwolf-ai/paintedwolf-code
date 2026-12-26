// Package observerset holds the callbacks a producer reports its events to.
package observerset

import (
	"cmp"
	"iter"
	"slices"
	"sync"
)

// Set's zero value is empty. It must not be copied after use.
type Set[F any] struct {
	mu      sync.Mutex
	last    uint64
	entries []entry[F]
}

type entry[F any] struct {
	id      uint64
	observe F
}

// Add registers observe until the returned withdrawal runs. A withdrawn
// observer is not called again, by a delivery already under way either. A call
// that has begun is the observer's own to end.
func (s *Set[F]) Add(observe F) (withdraw func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last++
	id := s.last
	s.entries = append(s.entries, entry[F]{id: id, observe: observe})
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.entries = slices.DeleteFunc(s.entries, func(e entry[F]) bool { return e.id == id })
	}
}

// All yields the observers in registration order, without those registered
// after it begins. It looks each one up at its turn: a list copied at the start
// would call observers withdrawn meanwhile and keep everything they refer to
// in memory until the last call returns. No lock is held while one runs.
func (s *Set[F]) All() iter.Seq[F] {
	return func(yield func(F) bool) {
		s.mu.Lock()
		until := s.last
		s.mu.Unlock()
		for after := uint64(0); ; {
			next, ok := s.next(after, until)
			if !ok || !yield(next.observe) {
				return
			}
			after = next.id
		}
	}
}

func (s *Set[F]) next(after, until uint64) (entry[F], bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i, _ := slices.BinarySearchFunc(s.entries, after+1, func(e entry[F], id uint64) int { return cmp.Compare(e.id, id) })
	if i == len(s.entries) || s.entries[i].id > until {
		return entry[F]{}, false
	}
	return s.entries[i], true
}
