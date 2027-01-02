package workerworkspace

import (
	"context"

	"github.com/lycaon/lycaon/internal/call"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type Sessions interface {
	Get(context.Context, string) (*api.Session, error)
}
type Workspace interface {
	Roots(context.Context, *api.Session) ([]projectroot.RootRef, error)
}
type Tasks interface {
	Get(string) (*api.WorkerTask, bool)
	ReadTask(context.Context, string) (*api.WorkerTask, bool, error)
}
type Branches interface {
	CheckFolder(context.Context, string) error
	ClaimWorkerBranch(context.Context, string) (*api.WorkerTask, error)
}

// Siblings lists the jobs of a chat.
type Siblings interface {
	ListBySession(context.Context, string, string, ...api.WorkerStatus) ([]api.WorkerTask, error)
}
type Calls interface {
	Reserve(context.Context, string, []string, string) (*call.ReservationResult, error)
	Release(context.Context, string, []string, string) error
	ReleaseAll(context.Context, string, string) error
	ListActiveReservations(context.Context, string) ([]call.ActiveReservation, error)
}
type ReviewAssignments interface {
	ReviewBinding(context.Context, string) (*reviewcoverage.Binding, error)
}
type Service struct {
	WorkspaceTrackerRegistry
	WorkspaceObservationOps
	store                  Sessions
	workspace              Workspace
	tasks                  Tasks
	branches               Branches
	siblings               Siblings
	calls                  Calls
	reviewAssignments      ReviewAssignments
	events                 *events.Publisher
	Touches                *TouchLedger
	branchState            func(string) (tools.BranchWorkspace, error)
	unregisterRepoObserver func()
	names                  workercompletion.WorkerNames
}

// SetSiblings sets where the other workers of a chat are read.
func (m *Service) SetSiblings(siblings Siblings) { m.siblings = siblings }

// SetWorkerNames names the siblings that hold reserved paths.
func (m *Service) SetWorkerNames(names workercompletion.WorkerNames) { m.names = names }

func New(sessions Sessions, workspace Workspace, branchState func(string) (tools.BranchWorkspace, error)) *Service {
	s := &Service{store: sessions, workspace: workspace, branchState: branchState, Touches: NewTouchLedger()}
	s.WorkspaceTrackerRegistry.svc = s
	s.WorkspaceObservationOps.svc = s
	s.SetViewCapabilitiesResolver(resolvePreparedBranchViewCapabilities)
	s.unregisterRepoObserver = repochange.RegisterObserver(func(ctx context.Context, ev repochange.Event) {
		handleWorkspaceRepoChange(s, ctx, ev)
	})
	return s
}

func (m *Service) Close() {
	if m != nil && m.unregisterRepoObserver != nil {
		m.unregisterRepoObserver()
	}
}
func (m *Service) SetTasks(tasks Tasks)                     { m.tasks = tasks }
func (m *Service) SetPublisher(publisher *events.Publisher) { m.events = publisher }

func (m *Service) SetBranches(branches Branches) { m.branches = branches }

func (m *Service) SetReviewAssignments(assignments ReviewAssignments) {
	if m != nil {
		m.reviewAssignments = assignments
	}
}
