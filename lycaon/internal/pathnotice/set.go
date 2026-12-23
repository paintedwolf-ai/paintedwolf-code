// Package pathnotice tells a caller that named files or folders changed. The
// notices come from the kernel for each path, so they arrive even while the
// macOS file event service loses events.
//
// A notice says only that something changed. The caller reads the path again to
// learn what.
package pathnotice

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Limit is how many files and folders the app follows this way at once. On
// macOS each takes one descriptor from the watch share of descriptors.Process.
const Limit = 4096

// screenReserve is the part of Limit that waits leave for what is on screen.
const screenReserve = 512

// ErrLimit means that the path cannot be followed now, so a caller that must
// hear of a change to it must not proceed as if it would.
var ErrLimit = errors.New("too many files and folders are being followed at once")

// Use says what a set is for, which decides its share of Limit.
type Use int

const (
	Wait Use = iota
	Screen
)

func (u Use) limit() int {
	if u == Screen {
		return Limit
	}
	return Limit - screenReserve
}

// Set is the paths one caller follows. To miss nothing, a caller arms each path
// before reading it: a later change then either shows in the read or arrives as
// a notice.
type Set struct {
	hub    *hub
	use    Use
	notify func(path string)
	// paths and round are guarded by the hub. A path armed in an earlier round
	// is dropped by Keep.
	paths map[string]uint64
	round uint64
}

// New returns an empty set. notify runs on the goroutine that reads every
// notice, so it must return at once and must not call the set.
func New(use Use, notify func(path string)) *Set {
	return &Set{hub: process, use: use, notify: notify, paths: make(map[string]uint64)}
}

// Arm follows one regular file or folder, through a link if path is one. A
// special file is not followed; its replacement shows in its folder.
func (s *Set) Arm(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return nil
	}
	return s.hub.arm(s, filepath.Clean(path), info)
}

// ArmTo follows root, every folder on the way to rel, and rel itself, as far as
// they exist. What is missing is announced by the last folder that exists.
func (s *Set) ArmTo(root, rel string) error {
	if err := s.Arm(root); err != nil {
		return err
	}
	current := root
	for _, part := range strings.Split(filepath.Clean(rel), string(filepath.Separator)) {
		if part == "." {
			continue
		}
		current = filepath.Join(current, part)
		if err := s.Arm(current); errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return nil
		} else if err != nil {
			return err
		}
	}
	return nil
}

// Keep drops every path not armed since the last Keep.
func (s *Set) Keep() { s.hub.keep(s) }

// Close drops every path. notify may still be running when it returns.
func (s *Set) Close() {
	if s != nil {
		s.hub.close(s)
	}
}
