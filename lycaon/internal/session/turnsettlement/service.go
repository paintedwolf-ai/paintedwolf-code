package turnsettlement

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/session/batchcontrol"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	"github.com/lycaon/lycaon/internal/session/turnclock"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

type Sessions interface {
	Get(context.Context, string) (*api.Session, error)
	SetSessionStatus(context.Context, string, api.SessionStatus) error
}
type Gate interface {
	InProgress(context.Context, string) bool
}
type WorkflowDomains struct {
	Phases  WorkflowPhases
	Policy  WorkflowPolicy
	Reports WorkflowReports
}
type WorkflowPhases interface {
	ReconcileTurnCompletion(ctx context.Context, sessionID string) error
}
type WorkflowReports interface {
	MaybeDeliverTopologyReport(ctx context.Context, sessionID, messageID string) error
}
type WorkflowPolicy interface {
	AssertSessionCompletion(context.Context, string) error
	CurrentPhase(ctx context.Context, sessionID string) string
}

type Workspace interface {
	ActivePath(context.Context, *api.Session) (string, error)
}
type Progress interface {
	Snapshot(context.Context, string) (progress.Snapshot, error)
}
type Service struct {
	deliverReport               func(context.Context, *api.Session, deferredTurnSettlement, string) (bool, error)
	store                       Sessions
	gate                        Gate
	prompt                      *promptstate.MutexRegistry
	status                      *execution.Status
	workspace                   Workspace
	batch                       *batchcontrol.Service
	runtime                     *coordinator.Runtime
	workflows                   *WorkflowDomains
	loopWorkflowSource          *loopwake.WorkflowDomains
	workerQueue                 workeroutcomes.CycleLedger
	progress                    Progress
	projectSandboxReconcile     ProjectSandboxReconcile
	deferredTurnSettlement      deferredTurnSettlementStore
	deferredWorkflowCompletions sync.Map
	engineStopping              atomic.Bool
	Clocks                      *turnclock.Service
	notices                     *guidance.StaticRejectFormatter
}

func New(store Sessions, gate Gate, prompt *promptstate.MutexRegistry, status *execution.Status, workspace Workspace, batch *batchcontrol.Service) *Service {
	return &Service{store: store, gate: gate, prompt: prompt, status: status, workspace: workspace, batch: batch}
}
func (m *Service) SetRuntime(runtime *coordinator.Runtime) { m.runtime = runtime }
func (m *Service) SetWorkflow(workflow *WorkflowDomains)   { m.workflows = workflow }
func (m *Service) SetWorkflowSource(source *loopwake.WorkflowDomains) {
	m.loopWorkflowSource = source
}
func (m *Service) SetWorkers(workers workeroutcomes.CycleLedger) { m.workerQueue = workers }
func (m *Service) SetProgress(p Progress)                        { m.progress = p }

// SetNotices binds the catalog whose entries carry settlement notice copy.
func (m *Service) SetNotices(notices *guidance.StaticRejectFormatter) { m.notices = notices }
func (m *Service) Defer(sessionID string, disposition api.SessionIdleDisposition) {
	m.deferredTurnSettlement.put(sessionID, disposition)
}
func (m *Service) Pending(sessionID string) bool {
	m.deferredTurnSettlement.mu.Lock()
	defer m.deferredTurnSettlement.mu.Unlock()
	_, ok := m.deferredTurnSettlement.bySession[sessionID]
	return ok
}
func (m *Service) PendingWorkflow(sessionID string) bool {
	_, ok := m.deferredWorkflowCompletions.Load(sessionID)
	return ok
}
func (m *Service) Forget(sessionID string) {
	m.deferredTurnSettlement.remove(sessionID)
	m.deferredWorkflowCompletions.Delete(sessionID)
}
