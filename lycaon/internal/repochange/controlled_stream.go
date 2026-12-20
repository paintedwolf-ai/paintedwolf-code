package repochange

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/fsnotify/fsnotify"
)

// controlledRoots holds the physical roots whose next watch opens a
// controlled stream instead of the platform's.
var controlledRoots sync.Map

// ControlStreamForTest gives root's watches, until release, a stream that
// carries no platform events: changes reach observers only through explicit
// notifications, so settling proves order on every platform.
func ControlStreamForTest(root string) (release func()) {
	key := physicalDir(root)
	controlledRoots.Store(key, struct{}{})
	return func() { controlledRoots.Delete(key) }
}

// openPlatformWatcher opens root's platform stream, or its controlled stream.
func openPlatformWatcher(root string) (platformWatcher, error) {
	if _, ok := controlledRoots.Load(physicalDir(root)); ok {
		return &controlledStream{
			watched: map[string]struct{}{},
			events:  make(chan fsnotify.Event),
			resync:  make(chan struct{}),
			errors:  make(chan error),
		}, nil
	}
	return newPlatformWatcher(root)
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

// AddAnchored records the watch; a controlled stream has no kernel binding
// that a replaced directory could invalidate.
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

// Flush proves order: the stream has no platform events in flight.
func (s *controlledStream) Flush(context.Context) SettleStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return SettleUnsettled
	}
	return SettleQuiet
}
