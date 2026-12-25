// Package taskgroup tracks API background work through cancellation and draining.
package taskgroup

import (
	"context"
	"sync"

	"github.com/lycaon/lycaon/internal/observability"
)

type Group struct {
	mu       sync.Mutex
	ctx      context.Context
	cancel   context.CancelFunc
	active   int
	epoch    uint64
	idle     chan struct{}
	services sync.WaitGroup
}

// GoService runs a loop that lives as long as parent and the server. Wait
// drains it only after Stop, so an idle wait never blocks on a service.
func (s *Group) GoService(parent context.Context, fn func(ctx context.Context)) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	stopParent := context.AfterFunc(parent, cancel)
	stopServer := context.AfterFunc(s.Context(), cancel) //nolint:contextcheck // Server shutdown triggers cancellation.
	s.services.Go(func() {
		defer stopServer()
		defer stopParent()
		defer cancel()
		defer observability.GuardPanic("api.service")
		fn(ctx)
	})
}

// Go runs tracked work until server shutdown.
func (s *Group) Go(parent context.Context, fn func(ctx context.Context)) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	stop := context.AfterFunc(s.Context(), cancel) //nolint:contextcheck // Server shutdown triggers cancellation.
	s.mu.Lock()
	if s.active == 0 {
		s.idle = make(chan struct{})
	}
	s.active++
	s.epoch++
	s.mu.Unlock()
	go func() {
		defer s.finish()
		defer cancel()
		defer stop()
		defer observability.GuardPanic("api.detached")
		fn(ctx)
	}()
}

func (s *Group) finish() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active--
	if s.active == 0 {
		close(s.idle)
	}
}

// Wait drains detached work; each busy interval has its own completion
// channel. After Stop it also drains services. It returns ctx's error while work still runs.
func (s *Group) Wait(ctx context.Context) error {
	s.mu.Lock()
	done := s.idle
	idle := s.active == 0
	s.mu.Unlock()
	if !idle {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if s.Context().Err() == nil {
		return nil
	}
	stopped := make(chan struct{})
	go func() { s.services.Wait(); close(stopped) }()
	select {
	case <-stopped:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Epoch increases each time detached work is admitted, so callers draining
// multiple subsystems can tell whether a pass spawned new detached work.
func (s *Group) Epoch() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.epoch
}

// Busy reports whether any detached work is currently running.
func (s *Group) Busy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active > 0
}

func (s *Group) Context() context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx == nil {
		s.ctx, s.cancel = context.WithCancel(context.Background())
	}
	return s.ctx
}

func (s *Group) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel == nil {
		s.ctx, s.cancel = context.WithCancel(context.Background())
	}
	s.cancel()
}
