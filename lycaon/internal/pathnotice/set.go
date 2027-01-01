// Package pathnotice tells a caller that named files or folders changed. The
// notices come from the kernel for each path, so they arrive even while the
// macOS file event service loses events.
//
// A notice says only that something changed. The caller reads the path again to
// learn what.
package pathnotice

import (
	"errors"
	"os"
	"path/filepath"
)

// maxPaths is how many paths are followed at once. On macOS each path takes
// one descriptor from the watch share of descriptors.Process.
const maxPaths = 512

// ErrLimit means that the path is not followed, so no notice will come for it.
var ErrLimit = errors.New("too many files and folders are being followed at once")

// Set is the paths one caller follows. To miss nothing, a caller follows its
// paths before reading them: a later change then either shows in the read or
// arrives as a notice.
type Set struct {
	hub    *hub
	notify func(path string)
	// paths is guarded by the hub.
	paths map[string]struct{}
}

// FollowResult reports which paths a Follow call newly registered and which
// could not be followed (for example, at the process-wide path limit or when a
// path was absent).
type FollowResult struct {
	Added  []string
	Missed map[string]error
}

// New returns an empty set. notify runs on the goroutine that reads every
// notice, so it must return at once and must not call the set.
func New(notify func(path string)) *Set {
	return &Set{hub: process, notify: notify, paths: make(map[string]struct{})}
}

// Follow replaces the set's followed paths with paths, in the caller's given
// order. It first releases paths not in the new list so a swap near the limit
// frees its own slots before arming new paths, while paths present in both
// lists keep their registration without a gap. Special files are skipped; their
// replacement shows in their folder.
func (s *Set) Follow(paths []string) FollowResult {
	ordered := make([]string, 0, len(paths))
	want := make(map[string]struct{}, len(paths))
	for _, raw := range paths {
		p := filepath.Clean(raw)
		if _, dup := want[p]; dup {
			continue
		}
		want[p] = struct{}{}
		ordered = append(ordered, p)
	}
	s.hub.retain(s, want)
	var result FollowResult
	recordMiss := func(path string, err error) {
		if result.Missed == nil {
			result.Missed = make(map[string]error)
		}
		result.Missed[path] = err
	}
	for _, p := range ordered {
		info, err := os.Stat(p)
		if err != nil {
			s.hub.leavePath(s, p)
			recordMiss(p, err)
			continue
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			continue
		}
		added, err := s.hub.arm(s, p, info)
		if err != nil {
			recordMiss(p, err)
			continue
		}
		if added {
			result.Added = append(result.Added, p)
		}
	}
	return result
}

// Arm adds one path while a query walks a folder. A link is followed through
// its parent, never through the object it names.
func (s *Set) Arm(path string) error {
	p := filepath.Clean(path)
	info, err := os.Lstat(p)
	if err != nil || !info.IsDir() && !info.Mode().IsRegular() {
		return err
	}
	_, err = s.hub.arm(s, p, info)
	return err
}

// Close drops every path. notify may still be running when it returns.
func (s *Set) Close() {
	if s != nil {
		s.hub.close(s)
	}
}
