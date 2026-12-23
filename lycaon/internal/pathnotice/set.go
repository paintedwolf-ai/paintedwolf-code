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

// Limit is how many files and folders the app follows this way at once. On
// macOS each takes one descriptor from the watch share of descriptors.Process.
const Limit = 512

// ErrLimit means that the path is not followed, so no notice will come for it.
var ErrLimit = errors.New("too many files and folders are being followed at once")

// Set is the paths one caller follows. To miss nothing, a caller arms each path
// before reading it: a later change then either shows in the read or arrives as
// a notice.
type Set struct {
	hub    *hub
	notify func(path string)
	// paths and round are guarded by the hub. A path armed in an earlier round
	// is dropped by Keep.
	paths map[string]uint64
	round uint64
}

// New returns an empty set. notify runs on the goroutine that reads every
// notice, so it must return at once and must not call the set.
func New(notify func(path string)) *Set {
	return &Set{hub: process, notify: notify, paths: make(map[string]uint64)}
}

// Arm follows one regular file or folder, through a link if path is one. A
// special file is not followed; its replacement shows in its folder. added means
// that the set was not following what has this name now, so the caller has heard
// of no change to it so far.
func (s *Set) Arm(path string) (added bool, err error) {
	info, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return false, nil
	}
	return s.hub.arm(s, filepath.Clean(path), info)
}

// Keep drops every path not armed since the last Keep.
func (s *Set) Keep() { s.hub.keep(s) }

// Close drops every path. notify may still be running when it returns.
func (s *Set) Close() {
	if s != nil {
		s.hub.close(s)
	}
}
