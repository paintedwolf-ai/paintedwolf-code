package repochangetest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/fsnotify/fsnotify"
	"github.com/lycaon/lycaon/internal/repochange"
)

var controlledMu sync.Mutex
var controlledRoots = make(map[string]int)

func controlledWatcher(root string) repochange.PlatformWatcher {
	key := repochange.PhysicalKey(root)
	controlledMu.Lock()
	active := controlledRoots[key] > 0
	controlledMu.Unlock()
	if !active {
		return nil
	}
	return &controlledStream{
		watched: map[string]struct{}{},
		events:  make(chan fsnotify.Event),
		resync:  make(chan struct{}),
		errors:  make(chan error),
	}
}

type controlledStream struct {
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

// Controlled streams have no kernel binding to replace.
func (s *controlledStream) AddAnchored(path string, _ *os.File) (bool, error) {
	return false, s.Add(path)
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

// No platform events can be in flight.
func (s *controlledStream) Flush(context.Context) repochange.SettleStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return repochange.SettleUnsettled
	}
	return repochange.SettleQuiet
}
