// Package worker defines the persistent worker queue and in-session worker ring.
package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerprogress"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

var ErrNoPendingJobs = errors.New("no pending worker jobs")
var ErrMaxWorkers = errors.New("max workers reached")

const MaxWorkers = 48

// TaskAdmission guards worker admission against session stop.
type TaskAdmission interface {
	WithTaskAdmission(ctx context.Context, task api.WorkerTask, fn func() error) error
}

// ClaimRequest selects which pending jobs a claimer may take.
type ClaimRequest struct {
	ProjectID       string
	ClaimedBy       string
	ExecutionTarget api.ExecutionTarget
}

// TxJobHooks inserts a prepared worker job and stages its outbox event inside
// the caller's SQLite transaction.
type TxJobHooks struct {
	Insert   func(ctx context.Context, tx *sql.Tx) error
	Announce func(ctx context.Context, tx *sql.Tx) error
}

// WorkerQueue persists worker jobs from pending through terminal state.
type WorkerQueue interface {
	TaskAdmission
	Enqueue(ctx context.Context, task api.WorkerTask) (string, error)
	EnqueueWithTx(ctx context.Context, projectID string, task api.WorkerTask, write func(ctx context.Context, prepared api.WorkerTask, hooks TxJobHooks) (string, error)) (api.WorkerTask, error)
	PrepareEnqueue(ctx context.Context, projectID string, task *api.WorkerTask) error
	PublishEnqueued(ctx context.Context, jobID string)
	// CommitStart runs write in one transaction behind the session's admission
	// gate and wakes claimers after it commits.
	CommitStart(ctx context.Context, task api.WorkerTask, write func(tx *sql.Tx) error) error
	InsertTaskTx(ctx context.Context, tx *sql.Tx, task api.WorkerTask) error
	AnnounceTaskTx(ctx context.Context, tx *sql.Tx, jobID string) error
	ClaimNext(ctx context.Context, req ClaimRequest) (*api.WorkerTask, error)
	Complete(ctx context.Context, claimed *api.WorkerTask, result api.WorkerResult) (bool, error)
	CompleteDelivered(ctx context.Context, claimed *api.WorkerTask, result api.WorkerResult) (bool, error)
	// Retry closes the current attempt and returns the semantic job to pending.
	Retry(ctx context.Context, claimed *api.WorkerTask, err error) (bool, error)
	Park(ctx context.Context, claimed *api.WorkerTask) (bool, error)
	ResumeReadyWaits(ctx context.Context) (int, error)
	Fail(ctx context.Context, claimed *api.WorkerTask, err error) (bool, error)
	// RequestCancellation records a stop and fences the job's claims and outcomes.
	RequestCancellation(ctx context.Context, id string, stop workerrecords.Stop) (bool, error)
	RequestClaimCancellation(ctx context.Context, claimed *api.WorkerTask) (bool, error)
	// StopExecution fences the job and joins runtime without discarding its workspace.
	StopExecution(ctx context.Context, id string) error
	Cancel(ctx context.Context, id string, result *api.WorkerResult) error
	FinishCanceled(ctx context.Context, id string, result *api.WorkerResult) error
	SetChildSessionID(ctx context.Context, jobID, childSessionID string) error
	PublishWorkerProgress(ctx context.Context, workerJobID string, snap workerprogress.Snapshot, checkpoint bool) error
	RenewClaim(ctx context.Context, jobID, claimToken string) (bool, error)
	// TurnLostAgain reports a job whose recovered turn the app lost a second
	// time. Its turn does not run again by itself.
	TurnLostAgain(ctx context.Context, jobID string) (bool, error)
	RecoverExpiredClaims(ctx context.Context) ([]api.WorkerTask, error)
	MarkOutcomeDeliveredFor(ctx context.Context, jobID string, kind OutcomeKind, outcomeID string) (bool, error)
	MarkOutcomeDelivered(ctx context.Context, jobID string) error
}

// WorkerTasks reads persisted worker jobs; it changes none of them.
type WorkerTasks interface {
	List(ctx context.Context, projectID string, status ...api.WorkerStatus) ([]api.WorkerTask, error)
	ListSessionPage(ctx context.Context, query SessionPageQuery) (SessionPage, error)
	ListBySession(ctx context.Context, projectID, sessionID string, status ...api.WorkerStatus) ([]api.WorkerTask, error)
	ListByWorkflowRunID(ctx context.Context, runID string, status ...api.WorkerStatus) ([]api.WorkerTask, error)
	ListCancellationRequestsByRunID(ctx context.Context, runID string) ([]api.WorkerTask, error)
	Get(jobID string) (*api.WorkerTask, bool)
	ReadTask(ctx context.Context, jobID string) (*api.WorkerTask, bool, error)
	// AttemptsSpent counts the attempts that weigh against the job's budget. One
	// that ended in a wait or a question did what it should and does not.
	// An accepted report leaves only settling, which has a budget of its own:
	// reported says so, and only later attempts count.
	AttemptsSpent(ctx context.Context, jobID string) (spent int, reported bool, err error)
	GetLatestByChildSessionID(ctx context.Context, childSessionID string) (*api.WorkerTask, bool, error)
	GetPendingOutcome(ctx context.Context, jobID string) (PendingOutcome, bool, error)
	ListPendingOutcomes(ctx context.Context) ([]api.WorkerTask, error)
}

var _ WorkerTasks = (*TaskReads)(nil)

// admitWorkerTransition holds session admission until the claim transition commits.
func admitWorkerTransition(ctx context.Context, admission TaskAdmission, claimed *api.WorkerTask, transition func() (bool, error)) (bool, error) {
	if claimed == nil {
		return false, fmt.Errorf("claimed worker task required")
	}
	var won bool
	err := admission.WithTaskAdmission(ctx, *claimed, func() error {
		var err error
		won, err = transition()
		return err
	})
	return won, err
}

// WorkflowDomains binds independent run and task admission resources.
type WorkflowDomains struct {
	Runs  WorkflowRunAdmission
	Tasks WorkflowTaskAdmission
}

type WorkflowRunAdmission interface {
	AssertRunnable(ctx context.Context, runID string) error
}
type WorkflowTaskAdmission interface {
	AssertWorkerTask(ctx context.Context, task *api.WorkerTask) error
}

type subjectQueue interface {
	Get(string) (*api.WorkerTask, bool)
}

func captureWorkerSubject(tctx tools.ToolContext, queue subjectQueue, id string) {
	if queue == nil {
		return
	}
	task, ok := queue.Get(strings.TrimSpace(id))
	if ok && task != nil && strings.TrimSpace(task.ParentSessionID) == strings.TrimSpace(tctx.Identity.SessionID) {
		tctx.SetDisplaySubject(task.Brief)
	}
}

// ExecuteFailureRenderer renders Den-facing worker execute failure copy.
type ExecuteFailureRenderer interface {
	RenderExecuteFailure(err error) api.WorkerFailure
}

// ExecuteFailureCode maps a worker execute error to a user-notice code.
func ExecuteFailureCode(err error) string {
	if err == nil {
		return "worker_execute_failed"
	}
	if errors.Is(err, promptloop.ErrLLMTurnTimeout) {
		return "worker_model_timeout"
	}
	if errors.Is(err, workspace.ErrWorkspaceStorageExhausted) {
		return "worker_workspace_disk_full"
	}
	var mismatch *workerlane.WorkspaceMismatchError
	if errors.As(err, &mismatch) {
		return policycode.WorkerLaneWorkspaceMismatch.String()
	}
	if _, unsaved := errors.AsType[*UnsavedChangesError](err); unsaved {
		return "worker_workspace_unavailable"
	}
	var unreadable *workspace.BranchUnreadableError
	if _, missing := errors.AsType[*workspace.MissingRepositoryError](err); missing || errors.As(err, &unreadable) || errors.Is(err, ErrWorkerBranchClaimFailed) ||
		errors.Is(err, ErrWorkerBranchUnread) || errors.Is(err, errRoundStartUnread) || errors.Is(err, workerworkspace.ErrTaskUnavailable) || errors.Is(err, workerworkspace.ErrTaskUnread) {
		return "worker_workspace_unavailable"
	}
	if errors.Is(err, promptloop.ErrOwnerUnsettled) {
		return "worker_owner_unsettled"
	}
	return "worker_execute_failed"
}

// RunnableWakeSource exposes process-local runnable notifications to a claimer.
type RunnableWakeSource interface {
	RunnableWake() <-chan struct{}
}

// RunnableNotifier announces newly claimable durable queue state.
type RunnableNotifier interface {
	NotifyRunnable()
}

// QueueWakes are a queue's process-local notifications. Runnable follows new
// claimable work. Outcomes follows every commit that leaves an outcome to
// deliver, whichever operation ended the job.
type QueueWakes struct {
	Runnable <-chan struct{}
	Outcomes <-chan struct{}
}

// WakeSource exposes a queue's notifications to its poller.
type WakeSource interface {
	Wakes() QueueWakes
}

// wakeSignal tells one reader that durable state changed. Raises coalesce, so
// the reader reads all of that state for each wake.
type wakeSignal struct {
	wake chan struct{}
}

func newWakeSignal() *wakeSignal {
	return &wakeSignal{wake: make(chan struct{}, 1)}
}

func (s *wakeSignal) raise() {
	if s == nil {
		return
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *wakeSignal) raised() <-chan struct{} {
	if s == nil {
		return nil
	}
	return s.wake
}

const maxWorkerExecutionAttempts = 3

// PermanentExecutionError prevents retries for invalid durable input.
type PermanentExecutionError struct {
	Err error
}

func (e *PermanentExecutionError) Error() string {
	if e == nil || e.Err == nil {
		return "permanent worker execution failure"
	}
	return e.Err.Error()
}

func (e *PermanentExecutionError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// settleFailedClaim returns a claim that ended in runErr to the queue, or
// fails its job. What stopped the model no longer matters once its report was
// accepted: the next attempt settles the job without it. beforeFail ends what
// could still write to the job's files, which a failure saves.
func settleFailedClaim(ctx context.Context, queue WorkerQueue, tasks WorkerTasks, claimed *api.WorkerTask, runErr error, beforeFail func() error) (won, returned bool, err error) {
	if _, missing := errors.AsType[*workspace.MissingRepositoryError](runErr); missing {
		won, err = queue.Fail(ctx, claimed, runErr)
		return won, false, err
	}
	spent, reported, err := tasks.AttemptsSpent(ctx, claimed.ID)
	if err != nil {
		return false, false, err
	}
	_, damaged := errors.AsType[*workerrecords.InstructionDamage](runErr)
	if !damaged && spent < maxWorkerExecutionAttempts && (reported || executionErrorRetryable(runErr)) {
		won, err = queue.Retry(ctx, claimed, runErr)
		return won, true, err
	}
	if err := beforeFail(); err != nil {
		return false, false, err
	}
	won, err = queue.Fail(ctx, claimed, runErr)
	return won, false, err
}

func executionErrorRetryable(err error) bool {
	var permanent *PermanentExecutionError
	var thinking *llm.ThinkingOverrideError
	if errors.As(err, &thinking) {
		return false
	}
	var unreadable *workspace.BranchUnreadableError
	if errors.As(err, &permanent) || errors.As(err, &unreadable) || errors.Is(err, context.Canceled) || errors.Is(err, lifecycle.ErrStopping) || errors.Is(err, ErrClaimLost) {
		return false
	}
	if empty, ok := failure.AsProviderEmptyCompletion(err); ok && !empty.Retryable {
		return false
	}
	if _, ok := providerretry.AsProviderRequestRejected(err); ok {
		return false
	}
	switch {
	case errors.Is(err, failure.ErrProviderNotConfigured),
		errors.Is(err, failure.ErrProviderOutputTruncated),
		errors.Is(err, failure.ErrProviderContextTooSmall),
		errors.Is(err, failure.ErrProviderToolCallsUnsupported),
		errors.Is(err, failure.ErrProviderToolCallsInProse),
		errors.Is(err, workspace.ErrWorkspaceStorageExhausted),
		errors.Is(err, ErrWorkerBranchClaimFailed),
		errors.Is(err, workerworkspace.ErrTaskUnavailable),
		errors.Is(err, promptloop.ErrOwnerUnsettled):
		return false
	default:
		return true
	}
}

// WorkersConfig configures the local worker poller and executor instance.
type WorkersConfig struct {
	Wait              workeroutcomes.WaitReports `yaml:"wait"`
	UnreadableChanges string                     `yaml:"unreadable_changes"`
	OverlapGuidance   string                     `yaml:"overlap_guidance"`
	Poller            struct {
		MaxConcurrency        int `yaml:"max_concurrency"`
		MaintenanceIntervalMs int `yaml:"maintenance_interval_ms"`
	} `yaml:"poller"`
	Executor struct {
		InstanceID             string `yaml:"instance_id"`
		DefaultExecutionTarget string `yaml:"default_execution_target"`
	} `yaml:"executor"`
	Rounds struct {
		ToollessResponseBound       int `yaml:"toolless_response_bound"`
		ConsumptionNoticeModelCalls int `yaml:"consumption_notice_model_calls"`
		QuietNoticeAfterMs          int `yaml:"quiet_notice_after_ms"`
	} `yaml:"rounds"`
}

// RoundPolicy returns the configured worker round policy.
func (c WorkersConfig) RoundPolicy() spawn.RoundPolicy {
	return spawn.RoundPolicy{
		ToollessResponseBound:       c.Rounds.ToollessResponseBound,
		ConsumptionNoticeModelCalls: c.Rounds.ConsumptionNoticeModelCalls,
		QuietNoticeAfter:            time.Duration(c.Rounds.QuietNoticeAfterMs) * time.Millisecond,
	}
}

var (
	bundledWorkersOnce sync.Once
	bundledWorkers     WorkersConfig
	bundledWorkersErr  error
)

// DefaultWorkersConfig returns the shipped workers config.
// Fail-closed: panics if the bundled file cannot be loaded.
func DefaultWorkersConfig() WorkersConfig {
	bundledWorkersOnce.Do(func() {
		bundledWorkers, bundledWorkersErr = LoadWorkersConfig()
	})
	if bundledWorkersErr != nil {
		panic(bundledWorkersErr)
	}
	return bundledWorkers
}

// LoadWorkersConfig reads the shipped workers.yaml. Missing or invalid fails
// closed. Zero fields after unmarshal are filled from spawn caps / local
// execution defaults.
func LoadWorkersConfig() (WorkersConfig, error) {
	data, err := config.Read(config.Workers)
	if err != nil {
		return WorkersConfig{}, fmt.Errorf("read workers config: %w", err)
	}
	var cfg WorkersConfig
	if err := config.DecodeYAML(data, &cfg); err != nil {
		return WorkersConfig{}, fmt.Errorf("parse workers config: %w", err)
	}
	wait := cfg.Wait
	for _, report := range []string{wait.InstructionsUnreadable, wait.AllIdle, wait.DispatchedFinished, wait.DecisionPending, wait.PrerequisiteAction, wait.RecoveryRequired} {
		if strings.TrimSpace(report) == "" {
			return WorkersConfig{}, fmt.Errorf("workers config requires all wait reports")
		}
	}
	if strings.TrimSpace(cfg.UnreadableChanges) == "" {
		return WorkersConfig{}, fmt.Errorf("missing unreadable_changes in workers config")
	}
	if strings.TrimSpace(cfg.OverlapGuidance) == "" {
		return WorkersConfig{}, fmt.Errorf("missing overlap_guidance in workers config")
	}
	if cfg.Poller.MaxConcurrency <= 0 {
		cfg.Poller.MaxConcurrency = spawn.MaxInFlightTaskWorkers
	}
	if cfg.Poller.MaintenanceIntervalMs <= 0 {
		cfg.Poller.MaintenanceIntervalMs = 5000
	}
	if strings.TrimSpace(cfg.Executor.InstanceID) == "" {
		cfg.Executor.InstanceID = "auto"
	}
	if strings.TrimSpace(cfg.Executor.DefaultExecutionTarget) == "" {
		cfg.Executor.DefaultExecutionTarget = string(api.ExecutionTargetLocal)
	}
	def := spawn.DefaultRoundPolicy()
	if cfg.Rounds.ToollessResponseBound <= 0 {
		cfg.Rounds.ToollessResponseBound = def.ToollessResponseBound
	}
	if cfg.Rounds.ConsumptionNoticeModelCalls <= 0 {
		cfg.Rounds.ConsumptionNoticeModelCalls = def.ConsumptionNoticeModelCalls
	}
	if cfg.Rounds.QuietNoticeAfterMs <= 0 {
		cfg.Rounds.QuietNoticeAfterMs = int(def.QuietNoticeAfter / time.Millisecond)
	}
	return cfg, nil
}

// ResolveInstanceID returns hostname:pid when cfg says auto.
func ResolveInstanceID(cfg WorkersConfig) string {
	id := strings.TrimSpace(cfg.Executor.InstanceID)
	if id == "" || strings.EqualFold(id, "auto") {
		host, _ := os.Hostname()
		if host == "" {
			host = "local"
		}
		return fmt.Sprintf("%s:%d", host, os.Getpid())
	}
	return id
}

// MaintenanceInterval returns the recovery cadence.
func (c WorkersConfig) MaintenanceInterval() time.Duration {
	return time.Duration(c.Poller.MaintenanceIntervalMs) * time.Millisecond
}
