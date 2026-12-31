package execution

import (
	"context"
	"sync"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectliveness"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	"github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/pkg/api"
)

type turnCancelEntry struct {
	id     uint64
	cancel context.CancelCauseFunc
}

// Lifetime manages prompt exclusion, cancellation, and the project runtime lease.
type Lifetime struct {
	scratch              *scratch.Folders
	processes            *bgprocess.Registry
	Prompt               promptstate.MutexRegistry
	Gate                 *lifecycle.State
	promptCancelMu       sync.Mutex
	nextCancelID         uint64
	promptCancel         map[string]turnCancelEntry
	userStopped          map[string]bool
	settlingContinuation map[string]bool
	mutationGate         *project.MutationGate
	projectLiveness      *projectliveness.Tracker
}

func NewLifetime(gate *lifecycle.State) *Lifetime                       { return &Lifetime{Gate: gate} }
func (m *Lifetime) SetMutationGate(gate *project.MutationGate)          { m.mutationGate = gate }
func (m *Lifetime) SetProjectLiveness(tracker *projectliveness.Tracker) { m.projectLiveness = tracker }

// BeginProject holds the project for a turn, which waits while the project changes.
func (m *Lifetime) BeginProject(ctx context.Context, sess *api.Session) (func(), error) {
	if m == nil || m.mutationGate == nil {
		return func() {}, nil
	}
	return m.mutationGate.AwaitTurn(ctx, sess.ProjectID, sess.IsWorkerChild())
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

func (m *Lifetime) CancelByUser(sessionID string) {
	if m == nil {
		return
	}
	m.promptCancelMu.Lock()
	entry, ok := m.promptCancel[sessionID]
	if ok {
		delete(m.promptCancel, sessionID)
	}
	settling := m.settlingContinuation[sessionID]
	if ok || settling {
		if m.userStopped == nil {
			m.userStopped = make(map[string]bool)
		}
		m.userStopped[sessionID] = true
		delete(m.settlingContinuation, sessionID)
	}
	m.promptCancelMu.Unlock()
	if ok && entry.cancel != nil {
		entry.cancel(ErrUserCancelled)
	}
}

// ClearUserStopped releases per-session stop and continuation-settlement state
// once a turn has settled or been definitively retired.
func (m *Lifetime) ClearUserStopped(sessionID string) {
	if m == nil {
		return
	}
	m.promptCancelMu.Lock()
	delete(m.userStopped, sessionID)
	delete(m.settlingContinuation, sessionID)
	m.promptCancelMu.Unlock()
}

// UserStoppedTurn reports whether a person stop targeted sessionID after its
// current turn registered, even if a host cancel had already consumed the
// cancellation callback.
func (m *Lifetime) UserStoppedTurn(sessionID string) bool {
	if m == nil {
		return false
	}
	m.promptCancelMu.Lock()
	defer m.promptCancelMu.Unlock()
	return m.userStopped[sessionID]
}

func (m *Lifetime) Cancel(sessionID string) { m.cancelWithCause(sessionID, context.Canceled) }

// CancelForContinuation cancels the active turn on sessionID so a committed
// workflow handoff can continue automatically once the turn settles.
func (m *Lifetime) CancelForContinuation(sessionID string) {
	if m == nil {
		return
	}
	m.promptCancelMu.Lock()
	entry, ok := m.promptCancel[sessionID]
	if ok {
		delete(m.promptCancel, sessionID)
		if m.settlingContinuation == nil {
			m.settlingContinuation = make(map[string]bool)
		}
		m.settlingContinuation[sessionID] = true
	}
	m.promptCancelMu.Unlock()
	if ok && entry.cancel != nil {
		entry.cancel(lifecycle.ErrHostContinuation)
	}
}

// CaptureForContinuation captures the currently registered turn on sessionID
// and returns a callback that cancels only that exact turn for continuation.
// If no turn is active, or if a newer turn has since replaced it, the callback
// is a no-op.
func (m *Lifetime) CaptureForContinuation(sessionID string) func() {
	if m == nil {
		return func() {}
	}
	m.promptCancelMu.Lock()
	entry, ok := m.promptCancel[sessionID]
	m.promptCancelMu.Unlock()
	if !ok || entry.id == 0 {
		return func() {}
	}
	targetID := entry.id
	return func() {
		m.promptCancelMu.Lock()
		cur, curOK := m.promptCancel[sessionID]
		if curOK && cur.id == targetID {
			delete(m.promptCancel, sessionID)
			if m.settlingContinuation == nil {
				m.settlingContinuation = make(map[string]bool)
			}
			m.settlingContinuation[sessionID] = true
		} else {
			curOK = false
		}
		m.promptCancelMu.Unlock()
		if curOK && cur.cancel != nil {
			cur.cancel(lifecycle.ErrHostContinuation)
		}
	}
}

func (m *Lifetime) cancelWithCause(sessionID string, cause error) {
	if m == nil {
		return
	}
	m.promptCancelMu.Lock()
	entry, ok := m.promptCancel[sessionID]
	if ok {
		delete(m.promptCancel, sessionID)
	}
	m.promptCancelMu.Unlock()
	if ok && entry.cancel != nil {
		entry.cancel(cause)
	}
}

func (m *Lifetime) RegisterCancel(sessionID string, cancel context.CancelCauseFunc) {
	if m == nil || cancel == nil {
		return
	}
	m.promptCancelMu.Lock()
	defer m.promptCancelMu.Unlock()
	if m.promptCancel == nil {
		m.promptCancel = make(map[string]turnCancelEntry)
	}
	if m.userStopped != nil {
		delete(m.userStopped, sessionID)
	}
	if m.settlingContinuation != nil {
		delete(m.settlingContinuation, sessionID)
	}
	if prev, ok := m.promptCancel[sessionID]; ok && prev.cancel != nil {
		prev.cancel(context.Canceled)
	}
	m.nextCancelID++
	m.promptCancel[sessionID] = turnCancelEntry{id: m.nextCancelID, cancel: cancel}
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
func (m *Lifetime) SetProcesses(processes *bgprocess.Registry) {
	m.processes = processes
}
