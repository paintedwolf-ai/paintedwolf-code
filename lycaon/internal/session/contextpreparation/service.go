// Package contextpreparation schedules disposable prefix work for the viewed chat.
package contextpreparation

import (
	"context"
	"log/slog"
	"sync"

	"github.com/lycaon/lycaon/pkg/api"
)

type Candidate struct {
	Key string
	Run func(context.Context) bool
}

// Target identifies the idle surface whose prefix is worth retaining.
type Target struct {
	Session, Project string
	Home             bool
	Mode             api.SessionMode
	Provider, Model  string
}

type Build func(context.Context, Target) (Candidate, error)

// Service retains one focus and serializes preparation behind cancellation.
type Service struct {
	mu                          sync.Mutex
	build                       Build
	wake                        chan struct{}
	done                        chan struct{}
	started, stopped, suspended bool
	focus                       Target
	activeSessions              map[string]bool
	homeViewers                 int
	homeDone                    chan struct{}
	completed                   string
	ctx                         context.Context
	revision                    uint64
	cancel                      context.CancelFunc
}

func New(build Build) *Service {
	return &Service{build: build, wake: make(chan struct{}, 1), done: make(chan struct{})}
}

func (s *Service) Focus(ctx context.Context, session, project string) {
	if s == nil || session == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.focusOnLocked(ctx, Target{Session: session, Project: project})
}

// HoldHome keeps the preparation focus while this client is presenting Home.
func (s *Service) HoldHome(ctx context.Context, choices api.HomeStartChoices) {
	if s == nil {
		return
	}
	mode := api.SessionModeAgent
	if choices.Mode != nil {
		mode = *choices.Mode
	}
	s.mu.Lock()
	if s.stopped || ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	s.focusOnLocked(ctx, Target{Home: true, Mode: mode, Provider: choices.ProviderID, Model: choices.Model})
	done := s.homeDone
	s.homeViewers++
	s.mu.Unlock()
	select {
	case <-ctx.Done():
	case <-done:
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.homeDone == done {
		s.homeViewers--
		if s.homeViewers == 0 {
			s.invalidateLocked()
			s.leaveHomeLocked()
			s.focus, s.ctx = Target{}, nil
		}
	}
}

func (s *Service) leaveHomeLocked() {
	if s.homeDone != nil {
		close(s.homeDone)
		s.homeDone = nil
		s.homeViewers = 0
	}
}

func (s *Service) focusOnLocked(ctx context.Context, target Target) {
	if s.stopped {
		return
	}
	if s.focus != target {
		s.invalidateLocked()
		s.leaveHomeLocked()
		if target.Home {
			s.homeDone = make(chan struct{})
		}
		s.focus = target
		s.suspended = target.Home && len(s.activeSessions) != 0
		s.ctx = context.WithoutCancel(ctx)
	}
	s.wakeLocked() //nolint:contextcheck // Preparation follows the retained focus lifetime, not the focus request.
}

// Changed invalidates only the focused scope; empty scope denotes device settings.
func (s *Service) Changed(session, project string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped || s.focus == (Target{}) || session != "" && session != s.focus.Session || project != "" && project != s.focus.Project {
		return
	}
	s.invalidateLocked()
	s.wakeLocked()
}

// Retry admits another attempt without interrupting an unchanged candidate.
func (s *Service) Retry(session string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.stopped && s.focus.Session == session {
		s.suspended = false
		s.wakeLocked()
	}
}

func (s *Service) invalidateLocked() {
	s.revision++
	s.completed = ""
	if s.cancel != nil {
		s.cancel()
	}
}

func (s *Service) wakeLocked() {
	if s.suspended || s.focus == (Target{}) {
		return
	}
	if !s.started {
		s.started = true
		go s.work()
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) work() {
	defer close(s.done)
	for range s.wake {
		s.mu.Lock()
		if s.stopped {
			s.mu.Unlock()
			return
		}
		if s.suspended || s.focus == (Target{}) {
			s.mu.Unlock()
			continue
		}
		ctx, cancel := context.WithCancel(s.ctx)
		focus, revision := s.focus, s.revision
		s.cancel = cancel
		s.mu.Unlock()
		candidate, err := s.build(ctx, focus)
		if err != nil {
			slog.DebugContext(ctx, "context preparation projection skipped", "session_id", focus.Session, "error", err)
		}
		s.mu.Lock()
		valid := err == nil && ctx.Err() == nil && revision == s.revision && candidate.Key != "" && candidate.Key != s.completed && candidate.Run != nil
		s.mu.Unlock()
		prepared := valid && candidate.Run(ctx)
		s.mu.Lock()
		if prepared && ctx.Err() == nil && revision == s.revision {
			s.completed = candidate.Key
		}
		cancel()
		s.cancel = nil
		s.mu.Unlock()
	}
}

func (s *Service) Stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return
	}
	s.stopped = true
	s.leaveHomeLocked()
	s.invalidateLocked()
	if s.started {
		select {
		case s.wake <- struct{}{}:
		default:
		}
	} else {
		close(s.done)
	}
}

func (s *Service) Wait(ctx context.Context) error {
	if s == nil {
		return nil
	}
	select {
	case <-s.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Suspend cancels preparation until the focused chat becomes idle.
func (s *Service) Suspend(session string, forget bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.focus.Session != session || s.stopped {
		return
	}
	s.invalidateLocked()
	s.suspended = true
	if forget {
		s.focus, s.ctx = Target{}, nil
	}
}
