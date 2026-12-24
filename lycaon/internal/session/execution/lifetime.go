package execution

import (
	"context"
	"sync"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectliveness"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	"github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/pkg/api"
)

// Lifetime owns prompt exclusion, cancellation, and the project runtime lease.
type Lifetime struct {
	scratch         *scratch.Folders
	processes       interface{ HasRunning(string) bool }
	Prompt          promptstate.MutexRegistry
	Gate            *lifecycle.State
	promptCancelMu  sync.Mutex
	promptCancel    map[string]context.CancelCauseFunc
	mutationGate    *project.MutationGate
	projectLiveness *projectliveness.Tracker
}

func NewLifetime(gate *lifecycle.State) *Lifetime                       { return &Lifetime{Gate: gate} }
func (m *Lifetime) SetMutationGate(gate *project.MutationGate)          { m.mutationGate = gate }
func (m *Lifetime) SetProjectLiveness(tracker *projectliveness.Tracker) { m.projectLiveness = tracker }
func (m *Lifetime) BeginProject(projectID string) (func(), error) {
	if m == nil || m.mutationGate == nil {
		return func() {}, nil
	}
	return m.mutationGate.BeginRuntime(projectID)
}
func (m *Lifetime) ClaimTurn(projectID, turnID string) func() {
	if m == nil || m.projectLiveness == nil {
		return func() {}
	}
	return m.projectLiveness.ClaimTurn(projectID, turnID)
}

// Attach makes a turn stoppable. A turn that cannot tell whether its chat is
// stopping does not begin.
func (m *Lifetime) Attach(parent context.Context, sessionID string) (context.Context, error) {
	if m == nil {
		return parent, nil
	}
	ctx, cancel := context.WithCancelCause(parent)
	// The stop context ignores the turn deadline.
	stop, stopCancel := context.WithCancel(context.WithoutCancel(parent))
	m.RegisterCancel(sessionID, func(cause error) {
		cancel(cause)
		stopCancel()
	})
	// Catch stop beginning before cancellation registration.
	if m.Gate != nil {
		if stopping, err := m.Gate.InProgress(parent, sessionID); err != nil {
			m.Cancel(sessionID)
			return nil, err
		} else if stopping {
			m.CancelByUser(sessionID)
		}
	}
	return hitl.WithStopContext(ctx, stop), nil
}

// Know lets a running turn see a stop of its chat, and settle, without a read.
func (m *Lifetime) Know(sess *api.Session) {
	if m != nil && m.Gate != nil && sess != nil {
		m.Gate.Know(sess.ID, tree.Root(sess))
	}
}

var ErrUserCancelled = lifecycle.ErrUserStopped

func (m *Lifetime) CancelByUser(sessionID string) { m.cancelWithCause(sessionID, ErrUserCancelled) }
func (m *Lifetime) Cancel(sessionID string)       { m.cancelWithCause(sessionID, context.Canceled) }
func (m *Lifetime) cancelWithCause(sessionID string, cause error) {
	if m == nil {
		return
	}
	m.promptCancelMu.Lock()
	cancel, ok := m.promptCancel[sessionID]
	if ok {
		delete(m.promptCancel, sessionID)
	}
	m.promptCancelMu.Unlock()
	if ok && cancel != nil {
		cancel(cause)
	}
}

func (m *Lifetime) RegisterCancel(sessionID string, cancel context.CancelCauseFunc) {
	if m == nil || cancel == nil {
		return
	}
	m.promptCancelMu.Lock()
	defer m.promptCancelMu.Unlock()
	if m.promptCancel == nil {
		m.promptCancel = make(map[string]context.CancelCauseFunc)
	}
	if prev, ok := m.promptCancel[sessionID]; ok {
		prev(context.Canceled)
	}
	m.promptCancel[sessionID] = cancel
}

func (m *Lifetime) Running(sessionID string) bool {
	if m == nil {
		return false
	}
	m.promptCancelMu.Lock()
	defer m.promptCancelMu.Unlock()
	_, ok := m.promptCancel[sessionID]
	return ok
}

func (m *Lifetime) SetScratch(folders *scratch.Folders) { m.scratch = folders }
func (m *Lifetime) ScratchFolders() *scratch.Folders    { return m.scratch }
func (m *Lifetime) SetProcesses(processes interface{ HasRunning(string) bool }) {
	m.processes = processes
}
