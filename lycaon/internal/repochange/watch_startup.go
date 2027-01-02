package repochange

import "context"

// watchStartup tracks whether a bound watcher is still reserving its opening
// cut or waiting for its opening resync publication to finish.
type watchStartup struct {
	starting       bool
	ready          chan struct{}
	openingPending bool
	openingReady   chan struct{}
}

func (s *watchStartup) begin() {
	s.starting = true
	s.ready = make(chan struct{})
	s.openingPending = true
	s.openingReady = make(chan struct{})
}

func (s *watchStartup) finishOpening() chan struct{} {
	s.openingPending = false
	ch := s.openingReady
	s.openingReady = nil
	return ch
}

func (s *watchStartup) finish() chan struct{} {
	s.starting = false
	ch := s.ready
	s.ready = nil
	return ch
}

func (w *worktreeWatcher) waitOpeningReservation(ctx context.Context) {
	if w == nil {
		return
	}
	w.mu.Lock()
	ready := w.startup.openingReady
	closed := w.closed
	w.mu.Unlock()
	if closed || ready == nil {
		return
	}
	select {
	case <-ready:
	case <-w.done:
	case <-ctx.Done():
	}
}

// waitStarted waits until the loop has noted the end of the opening delivery.
// Closing the watcher also ends its startup. It reports false when ctx ends first.
func (w *worktreeWatcher) waitStarted(ctx context.Context) bool {
	w.mu.Lock()
	ready := w.startup.ready
	w.mu.Unlock()
	if ready == nil {
		return true
	}
	select {
	case <-ready:
		return true
	case <-ctx.Done():
		return false
	}
}
