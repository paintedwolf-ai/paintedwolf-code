package chats

import (
	"context"
	"log/slog"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/queue"
	"github.com/lycaon/lycaon/internal/resourcelifecycle"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/checkpointcontrol"
	"github.com/lycaon/lycaon/internal/session/draftqueue"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/naming"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	"github.com/lycaon/lycaon/internal/session/protection"
	"github.com/lycaon/lycaon/internal/session/recovery"
	"github.com/lycaon/lycaon/internal/session/researchwarm"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

type Sessions interface {
	Delete(ctx context.Context, id string) error
	Get(ctx context.Context, id string) (*api.Session, error)
	GetWorktreeBinding(ctx context.Context, sessionID string) (*store.WorktreeBinding, bool, error)
	HasActiveProjectSessions(ctx context.Context, projectID string, activeSince time.Time) (bool, error)
	List(ctx context.Context) ([]*api.Session, error)
	ListProjectSummaries(ctx context.Context, q store.SummaryQuery) (store.SummaryPage, error)
	MovePinnedSession(ctx context.Context, id string, position int) error
	PinSession(ctx context.Context, id string) error
	SessionDeleteSet(ctx context.Context, rootSessionID string) ([]string, error)
	SessionTreeIDs(ctx context.Context, rootSessionID string) ([]string, error)
	SetMode(ctx context.Context, id string, mode api.SessionMode) (*api.Session, error)
	UnpinSession(ctx context.Context, id string) error
	UpdateSession(ctx context.Context, id string, fn func(*api.Session)) error
}

type Workers interface {
	AbortAllWorkers(context.Context, string, string, string) error
}

// Settlements ends file changes that a program of a chat left unfinished.
type Settlements interface {
	StopSettlements(ctx context.Context, sessionIDs []string) error
}

// Service manages chat membership, ordering, and session tree deletion.
type Service struct {
	Gate       *lifecycle.State
	Captures   *checkpointcontrol.Capture
	Naming     *naming.Service
	Research   *researchwarm.Service
	Protection *protection.Service
	Recovery   *recovery.Service
	Rewinds    *checkpointcontrol.Rewinds
	Drafts     *draftqueue.Service

	sessionStore  Sessions
	prompt        *promptstate.MutexRegistry
	queue         *queue.Store
	resources     *resourcelifecycle.Registry
	workers       Workers
	settlements   Settlements
	scratch       *scratch.Folders
	events        *events.Publisher
	processes     *bgprocess.Registry
	onUnavailable func(ctx context.Context, sessionID string)
	onDeleted     func(ctx context.Context, projectID string)
}

func New(sessionStore Sessions, prompt *promptstate.MutexRegistry, queue *queue.Store, resources *resourcelifecycle.Registry, l Lifecycle) *Service {
	return &Service{sessionStore: sessionStore, prompt: prompt, queue: queue, resources: resources, Gate: l.Gate, Captures: l.Captures, Naming: l.Naming, Research: l.Research, Protection: l.Protection, Recovery: l.Recovery, Rewinds: l.Rewinds, Drafts: l.Drafts}
}

func (m *Service) SetWorkers(workers Workers)                 { m.workers = workers }
func (m *Service) SetSettlements(settlements Settlements)     { m.settlements = settlements }
func (m *Service) SetScratch(scratch *scratch.Folders)        { m.scratch = scratch }
func (m *Service) SetPublisher(events *events.Publisher)      { m.events = events }
func (m *Service) SetProcesses(processes *bgprocess.Registry) { m.processes = processes }
func (m *Service) SetOnSessionUnavailable(fn func(ctx context.Context, sessionID string)) {
	m.onUnavailable = fn
}

// SetOnDeleted sets what hears the project of a deleted chat.
func (m *Service) SetOnDeleted(fn func(ctx context.Context, projectID string)) { m.onDeleted = fn }

func (m *Service) scratchNames(ctx context.Context, ids []string) ([]string, error) {
	if m.scratch == nil {
		return nil, nil
	}
	names := make([]string, 0, len(ids))
	for _, id := range ids {
		name, err := m.scratch.SessionName(ctx, id)
		if err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, nil
}

// removeScratch removes the scratch folders of deleted sessions, named in the same
// order. The folder of a session whose programs may still run stays.
func (m *Service) removeScratch(ctx context.Context, ids, names []string) {
	if m.scratch == nil {
		return
	}
	if m.processes != nil {
		var unused []string
		for i, name := range names {
			if m.processes.Lifecycle.ProgramsLeft(ids[i]) {
				m.scratch.KeepInUse(name)
			} else {
				unused = append(unused, name)
			}
		}
		names = unused
	}
	if len(names) == 0 {
		return
	}
	if err := m.scratch.Remove(context.WithoutCancel(ctx), names...); err != nil {
		slog.WarnContext(ctx, "remove deleted session scratch", "scratch_names", names, "error", err)
	}
}

type Lifecycle struct {
	Gate       *lifecycle.State
	Captures   *checkpointcontrol.Capture
	Naming     *naming.Service
	Research   *researchwarm.Service
	Protection *protection.Service
	Recovery   *recovery.Service
	Rewinds    *checkpointcontrol.Rewinds
	Drafts     *draftqueue.Service
}
