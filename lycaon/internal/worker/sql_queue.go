package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/events"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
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
	changes RoundChanges,
	report *api.WorkerChangeReport,
) string

// SQLQueue persists admitted worker rounds and their outcomes.
type SQLQueue struct {
	Branches          *BranchService
	maxRunning        int
	defaultTarget     api.ExecutionTarget
	onRunningCancel   func(context.Context, string) error
	activeExecution   func(string) bool
	workflowRuns      *WorkflowDomains
	sessionAdmission  func(context.Context, string) (func(), error)
	failureCatalog    ExecuteFailureRenderer
	criteriaEvaluator CriteriaEvaluator
	onRoundSettled    func(context.Context, string)
	onJobHeldByPause  func(context.Context, string, string) error
	store             *SQLStore
	reads             *TaskReads
	mu                sync.Mutex
	cancelReports     ChangeReportDeps
	cancelWriteLosses map[string][]string
	runnable          *wakeSignal
	outcomes          *wakeSignal
	waitLoop          WaitLoop
	changes           *jobChanges
	damaged           db.DamagedRows
}

// SetCancellationReports wires observations for cancellation and crash recovery.
func (q *SQLQueue) SetCancellationReports(deps ChangeReportDeps) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.cancelReports = deps
}

func (q *SQLQueue) recordCancelWriteLoss(jobID string, observed []string) []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	existing := q.cancelWriteLosses[jobID]
	for _, detail := range observed {
		detail = strings.TrimSpace(detail)
		if detail == "" {
			continue
		}
		dup := false
		for _, prev := range existing {
			if prev == detail {
				dup = true
				break
			}
		}
		if !dup {
			existing = append(existing, detail)
		}
	}
	if len(existing) > 0 {
		if q.cancelWriteLosses == nil {
			q.cancelWriteLosses = make(map[string][]string)
		}
		q.cancelWriteLosses[jobID] = existing
	}
	return append([]string(nil), existing...)
}

func (q *SQLQueue) clearCancelWriteLoss(jobID string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.cancelWriteLosses, jobID)
}

// SetSessionAdmission wires session admission.
func (q *SQLQueue) SetSessionAdmission(admit func(ctx context.Context, sessionID string) (leave func(), err error)) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.sessionAdmission = admit
}

// SetOnJobHeldByPause registers a callback invoked when a job returning to
// pending is immediately held by a paused workflow run.
func (q *SQLQueue) SetOnJobHeldByPause(fn func(ctx context.Context, jobID, workflowRunID string) error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.onJobHeldByPause = fn
}

func (q *SQLQueue) notifyHeldByPause(ctx context.Context, jobID string) {
	if q == nil || q.reads == nil || strings.TrimSpace(jobID) == "" {
		return
	}
	q.mu.Lock()
	fn := q.onJobHeldByPause
	q.mu.Unlock()
	if fn == nil {
		return
	}
	hostCtx := context.WithoutCancel(ctx)
	task, ok, err := q.reads.ReadTask(hostCtx, jobID)
	if err != nil {
		slog.ErrorContext(hostCtx, "worker: read job for pause-hold notice", "job_id", jobID, "err", err)
		return
	}
	if !ok || task == nil {
		return
	}
	runID := strings.TrimSpace(task.WorkflowRunID)
	if task.Status == api.WorkerStatusHeld && task.HoldReason == string(workerstate.HeldByPause) && runID != "" {
		if err := fn(hostCtx, jobID, runID); err != nil {
			slog.ErrorContext(hostCtx, "worker: report job held by pause", "job_id", jobID, "run_id", runID, "err", err)
		}
	}
}

// WithTaskAdmission guards worker admission against session stop.
func (q *SQLQueue) WithTaskAdmission(ctx context.Context, task api.WorkerTask, fn func() error) error {
	leave, err := q.AdmitSession(ctx, task.ParentSessionID)
	if err != nil {
		return err
	}
	defer leave()
	return fn()
}

// AdmitSession holds back a stop of the session until leave is called.
func (q *SQLQueue) AdmitSession(ctx context.Context, sessionID string) (leave func(), err error) {
	q.mu.Lock()
	admit := q.sessionAdmission
	q.mu.Unlock()
	sessionID = strings.TrimSpace(sessionID)
	if admit == nil || sessionID == "" {
		return func() {}, nil
	}
	leave, err = admit(ctx, sessionID)
	if errors.Is(err, tree.ErrChatRead) && !errors.Is(err, sessionstore.ErrSessionNotFound) {
		return nil, runstate.NotWritten(err)
	}
	return leave, err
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

// SQLServices binds queue transitions, task reads and promotion persistence
// to one installation.
type SQLServices struct {
	Queue      *SQLQueue
	Tasks      *TaskReads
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
	branches := &BranchService{store: store, changes: changes, preparations: make(map[string]api.WorkspacePreparation)}
	reads := &TaskReads{store: store, branches: branches}
	q := &SQLQueue{
		store: store, reads: reads, changes: changes, runnable: runnable, outcomes: newWakeSignal(),
		maxRunning: maxRunning, defaultTarget: api.ExecutionTargetLocal, Branches: branches,
	}

	return SQLServices{Queue: q, Tasks: reads, Promotions: &PromotionStore{store: store, changes: changes, runnable: runnable}}
}

func (q *SQLQueue) NotifyRunnable() {
	if q != nil {
		q.runnable.raise()
	}
}

func (q *SQLQueue) Wakes() QueueWakes {
	if q == nil {
		return QueueWakes{}
	}
	return QueueWakes{Runnable: q.runnable.raised(), Outcomes: q.outcomes.raised()}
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

// SettleLeftHeldJobs ends each pause hold that an earlier engine process left
// behind after its workflow run stopped holding workers, before any worker can
// start.
func (q *SQLQueue) SettleLeftHeldJobs(ctx context.Context) error {
	left, err := q.store.queries.ListLeftHeldWorkerJobs(ctx)
	if err != nil {
		return fmt.Errorf("list held jobs left behind: %w", err)
	}
	var errs []error
	for _, jobID := range left {
		if err := q.Cancel(ctx, jobID, nil); err != nil {
			errs = append(errs, fmt.Errorf("settle held job %s: %w", jobID, err))
		}
	}
	return errors.Join(errs...)
}

// jobChanges publishes derived board state after durable job transitions.
type jobChanges struct {
	store     *SQLStore
	publisher *events.Publisher
}

func (c *jobChanges) board(ctx context.Context, task api.WorkerTask, projectID string) {
	if c.publisher == nil {
		return
	}
	key := strings.TrimSpace(task.ProjectID)
	if key == "" {
		key = strings.TrimSpace(projectID)
	}
	c.publisher.PublishBoard(ctx, key, strings.TrimSpace(task.ParentSessionID))
}

func (c *jobChanges) byID(ctx context.Context, jobID string) {
	// Read the committed job even if its caller has canceled.
	lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sqlQueueGetTimeout)
	defer cancel()
	if task, ok := c.store.getTask(lookupCtx, jobID); ok {
		c.board(ctx, *task, task.ProjectID)
	}
}
