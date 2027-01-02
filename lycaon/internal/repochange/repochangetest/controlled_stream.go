package repochangetest

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sync"

	"github.com/fsnotify/fsnotify"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/repochange"
)

var controlledMu sync.Mutex

type streamControl struct {
	users   int
	barrier repochange.SettleStatus
	// stalled streams keep their promise of delivery but settle no more.
	stalled bool
}

var controlledRoots = make(map[string]streamControl)

func controlledWatcher(root string) repochange.PlatformWatcher {
	key := fspath.CanonicalPath(root)
	controlledMu.Lock()
	control, active := controlledRoots[key]
	if !active && filepath.Base(key) == ".git" {
		control, active = controlledRoots[filepath.Dir(key)]
	}
	controlledMu.Unlock()
	if !active {
		return nil
	}
	return &controlledStream{
		root:    key,
		barrier: control.barrier,
		watched: map[string]struct{}{},
		events:  make(chan fsnotify.Event),
		resync:  make(chan struct{}),
		errors:  make(chan error),
	}
}

type controlledStream struct {
	root    string
	barrier repochange.SettleStatus
	mu      sync.Mutex
	closed  bool
	watched map[string]struct{}
	events  chan fsnotify.Event
	resync  chan struct{}
	errors  chan error
}

func (s *controlledStream) Add(path string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return fmt.Errorf("controlled stream is closed")
	}
	s.watched[filepath.Clean(path)] = struct{}{}
	return nil
}

func (s *controlledStream) Remove(path string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.watched, filepath.Clean(path))
	return nil
}

func (s *controlledStream) WatchList() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.watched))
	for path := range s.watched {
		out = append(out, path)
	}
	slices.Sort(out)
	return out
}

func (s *controlledStream) HasWatch(path string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.watched[filepath.Clean(path)]
	return ok && !s.closed
}

func (s *controlledStream) EventChannel() <-chan fsnotify.Event { return s.events }
func (s *controlledStream) ResyncChannel() <-chan struct{}      { return s.resync }
func (s *controlledStream) ErrorChannel() <-chan error          { return s.errors }

func (s *controlledStream) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		close(s.events)
		close(s.resync)
		close(s.errors)
	}
	return nil
}

// Recursive keeps registration passes, which announce openings of their own,
// out of a stream whose events the test alone decides.
func (*controlledStream) Recursive() bool { return true }

// DeliveryProven reports whether the test lets this stream prove its delivery.
func (s *controlledStream) DeliveryProven() bool { return s.barrier == repochange.SettleQuiet }

// Coverage and proof of delivery are independent.
func (s *controlledStream) Flush(context.Context) repochange.SettleStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	controlledMu.Lock()
	stalled := controlledRoots[s.root].stalled
	controlledMu.Unlock()
	if s.closed || stalled {
		return repochange.SettleUnsettled
	}
	return s.barrier
}
