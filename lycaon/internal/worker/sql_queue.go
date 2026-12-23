package worker

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// sqlQueueGetTimeout bounds lookups without caller contexts.
const sqlQueueGetTimeout = 3 * time.Second

// CriteriaEvaluator computes JSON-encoded criterion outcomes before a worker round settles.
type CriteriaEvaluator func(
	ctx context.Context,
	task *api.WorkerTask,
	projectDir string,
	jobComplete bool,
	summary string,
	divergedPaths []string,
	report *api.WorkerChangeReport,
) string

// SQLQueue persists admitted worker rounds and their outcomes.
type SQLQueue struct {
	ParentReads       *ParentReadStore
	Branches          *BranchService
	maxRunning        int
	defaultTarget     api.ExecutionTarget
	onRunningCancel   func(context.Context, string) error
	activeExecution   func(string) bool
	workflowRuns      *WorkflowDomains
	sessionAdmission  func(context.Context, string, func() error) error
	failureCatalog    ExecuteFailureRenderer
	criteriaEvaluator CriteriaEvaluator
	onRoundSettled    func(context.Context, string)
	db                db.Handle
	store             *SQLStore
	mu                sync.Mutex
	cancelReports     ChangeReportDeps
	runnable          *wakeSignal
	outcomes          *wakeSignal
	changes           *jobChanges
}

// SetCancellationReports wires observations for cancellation and crash recovery.
func (q *SQLQueue) SetCancellationReports(deps ChangeReportDeps) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.cancelReports = deps
}

// SetSessionAdmission wires session admission.
func (q *SQLQueue) SetSessionAdmission(admit func(ctx context.Context, sessionID string, fn func() error) error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.sessionAdmission = admit
}

// WithTaskAdmission guards worker admission against session stop.
func (q *SQLQueue) WithTaskAdmission(ctx context.Context, task api.WorkerTask, fn func() error) error {
	q.mu.Lock()
	admit := q.sessionAdmission
	q.mu.Unlock()
	sessionID := strings.TrimSpace(task.ParentSessionID)
	if admit == nil || sessionID == "" {
		return fn()
	}
	return admit(ctx, sessionID, fn)
}

// SetFailureRenderer wires user-notice rendering for failed worker execute copy.
func (q *SQLQueue) SetFailureRenderer(renderer ExecuteFailureRenderer) {
	if q != nil {
		q.failureCatalog = renderer
	}
}

// SetRoundDeliveryHooks wires typed criteria evaluation and post-settlement closeout notification.
func (q *SQLQueue) SetRoundDeliveryHooks(
	eval CriteriaEvaluator,
	onSettled func(ctx context.Context, parentSessionID string),
) {
	if q == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.criteriaEvaluator = eval
	q.onRoundSettled = onSettled
}

// SetSettlementContinuation wires worker records and policy checks used when
// settlement admits a worker's next round and when a continuation job is
// claimed.
func SetSettlementContinuation(q *SQLQueue, records *workerrecords.Store, check SettlementAdmissionCheck) {
	if q == nil || q.store == nil {
		return
	}
	q.store.records = records
	q.store.settlementCheck = check
}

// SQLServices binds queue transitions and promotion persistence to one installation.
type SQLServices struct {
	Queue      *SQLQueue
	Promotions *PromotionStore
}

// NewSQLServices constructs components sharing persistence and committed notifications.
func NewSQLServices(database db.Handle, maxRunning int) SQLServices {
	if maxRunning <= 0 {
		maxRunning = MaxWorkers
	}
	store := NewSQLStore(database)
	changes := &jobChanges{store: store}
	runnable := newWakeSignal()
	q := &SQLQueue{
		ParentReads: &ParentReadStore{store: store},
		db:          database, store: store, changes: changes, runnable: runnable, outcomes: newWakeSignal(),
		maxRunning: maxRunning, defaultTarget: api.ExecutionTargetLocal,
		Branches: &BranchService{store: store, changes: changes, preparations: make(map[string]*api.WorkspacePreparation)},
	}

	return SQLServices{Queue: q, Promotions: &PromotionStore{store: store, changes: changes, runnable: runnable}}
}

func (q *SQLQueue) NotifyRunnable() {
	if q != nil {
		q.runnable.raise()
	}
}

func (q *SQLQueue) RunnableWake() <-chan struct{} {
	if q == nil {
		return nil
	}
	return q.runnable.raised()
}

// OutcomeWake is raised by every commit that leaves a worker outcome to deliver,
// whichever operation ended the job.
func (q *SQLQueue) OutcomeWake() <-chan struct{} {
	if q == nil {
		return nil
	}
	return q.outcomes.raised()
}

// SetWorkersConfig applies enqueue defaults.
func (q *SQLQueue) SetWorkersConfig(cfg WorkersConfig) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.defaultTarget = DefaultExecutionTarget(cfg)
	if cfg.Poller.MaxConcurrency > 0 {
		q.maxRunning = cfg.Poller.MaxConcurrency
	}
}

// SetRunningCancel is invoked when canceling a running job.
func (q *SQLQueue) SetRunningCancel(fn func(ctx context.Context, jobID string) error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.onRunningCancel = fn
}

// SetEventPublisher wires the derived board snapshot refresh.
func (q *SQLQueue) SetEventPublisher(p *events.Publisher) {
	q.changes.publisher = p
}

// SetEventOutbox makes each job transition and its wire event one commit.
func (q *SQLQueue) SetEventOutbox(outbox jobstate.JobEventOutbox) {
	if q != nil && q.store != nil {
		q.store.SetEventOutbox(outbox)
	}
}

// SetWorkflowDomains gates enqueue when a workflow run is paused or terminal.
func (q *SQLQueue) SetWorkflowDomains(domains *WorkflowDomains) {
	q.workflowRuns = domains
}
