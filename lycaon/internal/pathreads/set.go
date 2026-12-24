// Package pathreads records which paths a program's result depends on, so that
// a later change to one of them can be recognized.
package pathreads

import (
	"context"
	"path/filepath"
	"sync"
)

// Kind is what a program learned from a path.
type Kind uint8

const (
	// Entry is the path itself: whether it exists, what it is and what it holds.
	Entry Kind = iota + 1
	// Listing is which names a folder holds.
	Listing
	// Unknown is a read whose path could not be told.
	Unknown
)

type observerKey struct{}

// WithObserver lets observe see each path before a program reads it. Several
// goroutines may call it at once.
func WithObserver(ctx context.Context, observe func(Kind, string)) context.Context {
	return context.WithValue(ctx, observerKey{}, observe)
}

// Observer returns the observer of ctx, or nil.
func Observer(ctx context.Context) func(Kind, string) {
	observe, _ := ctx.Value(observerKey{}).(func(Kind, string))
	return observe
}

// Set is the paths one run read, by their physical address.
type Set struct {
	mu       sync.Mutex
	entries  map[string]struct{}
	listings map[string]struct{}
	// above holds every folder on the way to a path.
	above   map[string]struct{}
	unknown bool
}

// Add records one read. It is an observer.
func (s *Set) Add(kind Kind, path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries, s.listings, s.above = map[string]struct{}{}, map[string]struct{}{}, map[string]struct{}{}
	}
	if kind == Unknown || !filepath.IsAbs(path) {
		s.unknown = true
		return
	}
	path = filepath.Clean(path)
	if kind == Listing {
		s.listings[path] = struct{}{}
	} else {
		s.entries[path] = struct{}{}
	}
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		if _, known := s.above[dir]; known {
			return
		}
		s.above[dir] = struct{}{}
		if dir == filepath.Dir(dir) {
			return
		}
	}
}

// Complete reports whether every read is recorded. A program with a read that
// is not cannot be run again on a change.
func (s *Set) Complete() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.unknown
}

// Written reports whether new content or metadata at path can change the result.
func (s *Set) Written(path string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, read := s.entries[filepath.Clean(path)]
	return read
}

// Replaced reports whether creating, deleting or renaming path can change the
// result.
func (s *Set) Replaced(path string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	path = filepath.Clean(path)
	for _, in := range []struct {
		paths map[string]struct{}
		path  string
	}{
		{s.entries, path}, {s.listings, path}, {s.above, path},
		// The folder's names change, and its own times with them.
		{s.listings, filepath.Dir(path)}, {s.entries, filepath.Dir(path)},
	} {
		if _, read := in.paths[in.path]; read {
			return true
		}
	}
	return false
}
