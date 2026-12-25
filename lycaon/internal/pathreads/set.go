// Package pathreads records which paths a program's result depends on, so that
// a later change to one of them can be recognized.
package pathreads

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/fspath"
)

// Kind is what a program learned from a path.
type Kind uint8

const (
	// Entry is the path itself: whether it exists, what it is and what it holds.
	Entry Kind = iota + 1
	// Listing is which names a folder holds.
	Listing
	// Repository is the state of the project's repository, which has its own
	// notice of a change.
	Repository
	// Unknown is a read whose path could not be told, or anything else no
	// notice comes for, such as the time.
	Unknown
)

// Set is the paths one run read, by their physical address.
type Set struct {
	mu       sync.Mutex
	entries  map[string]struct{}
	listings map[string]struct{}
	// above holds every folder on the way to a path.
	above map[string]struct{}
	// stamps holds what each path was just before its first read.
	stamps              map[string]fspath.FileObservation
	repository, unknown bool
}

// Add records one read. It is an observer that refuses nothing.
func (s *Set) Add(kind Kind, path string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries, s.listings, s.above = map[string]struct{}{}, map[string]struct{}{}, map[string]struct{}{}
		s.stamps = map[string]fspath.FileObservation{}
	}
	if kind == Repository {
		s.repository = true
		return nil
	}
	if kind == Unknown || !filepath.IsAbs(path) {
		s.unknown = true
		return nil
	}
	path = filepath.Clean(path)
	if _, known := s.stamps[path]; !known {
		s.stamps[path] = stamp(path)
	}
	if kind == Listing {
		s.listings[path] = struct{}{}
	} else {
		s.entries[path] = struct{}{}
	}
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		if _, known := s.above[dir]; known {
			return nil
		}
		s.above[dir] = struct{}{}
		if dir == filepath.Dir(dir) {
			return nil
		}
	}
}

// Repository reports whether the result depends on the repository's state.
func (s *Set) Repository() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.repository
}

// Complete reports whether a notice comes for everything the result depends
// on. Only such a program can be run again on a change.
func (s *Set) Complete() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.unknown
}

// Overtaken reports whether a path is no longer as it was before its first
// read. The run may then have seen two states of its inputs, or an old one.
func (s *Set) Overtaken() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for path, before := range s.stamps {
		if stamp(path) != before {
			return true
		}
	}
	return false
}

// Paths lists every path read, by its physical address.
func (s *Set) Paths() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Keys(s.stamps))
}

// stamp is the zero value for a path that is not there.
func stamp(path string) fspath.FileObservation {
	info, err := os.Lstat(path)
	if err != nil {
		return fspath.FileObservation{}
	}
	return fspath.ObserveFile(info)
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
