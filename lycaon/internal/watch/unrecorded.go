package watch

import (
	"context"
	"log/slog"
	"sync"
)

// unrecorded holds what happened while the store could not take it, oldest first.
type unrecorded struct {
	mu   sync.Mutex
	held []func(context.Context) error
}

// RecordOrHold records something that happened. What the store cannot take is
// held until AskAgain, so record must read the facts it needs each time.
func (s *Store) RecordOrHold(ctx context.Context, record func(context.Context) error) {
	err := record(ctx)
	if err == nil {
		return
	}
	slog.WarnContext(ctx, "a watched event is held until the store takes it", "error", err)
	s.unrecorded.mu.Lock()
	defer s.unrecorded.mu.Unlock()
	s.unrecorded.held = append(s.unrecorded.held, record)
}

// AskAgain records every held event the store takes now.
func (s *Store) AskAgain(ctx context.Context) {
	if !s.Configured() {
		return
	}
	s.unrecorded.mu.Lock()
	held := s.unrecorded.held
	s.unrecorded.held = nil
	s.unrecorded.mu.Unlock()
	var kept []func(context.Context) error
	for _, record := range held {
		if record(ctx) != nil {
			kept = append(kept, record)
		}
	}
	s.unrecorded.mu.Lock()
	defer s.unrecorded.mu.Unlock()
	s.unrecorded.held = append(kept, s.unrecorded.held...)
}
