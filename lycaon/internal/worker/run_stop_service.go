package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/questionledgers"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/session/workerresults"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

const defaultRunStopReleaseTimeout = 5 * time.Second

// WorkerRunStopSession records worker hold/cancel outcomes on the coordinator transcript.
type WorkerRunStopSession interface {
	Hold(ctx context.Context, parentID string, in workerresults.HoldInput) error
}

// RunStopService coordinates worker shutdown and unstarted worker withdrawal.
type RunStopService struct {
	Queue          WorkerQueue
	Tasks          WorkerTasks
	Holds          WorkerRunStopSession
	Cancellations  WorkerCancellationProjection
	Reports        ChangeReportDeps
	Records        *workerrecords.Store
	ReleaseTimeout time.Duration
}

// CancelWorkersByRunID cancels and settles every worker in the run.
func (s *RunStopService) CancelWorkersByRunID(ctx context.Context, runID, reason string) error {
	if s == nil || s.Queue == nil || s.Tasks == nil {
		return nil
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return nil
	}
	tasks, err := s.Tasks.ListByWorkflowRunID(context.WithoutCancel(ctx), runID,
		api.WorkerStatusPending, api.WorkerStatusHeld, api.WorkerStatusRunning, api.WorkerStatusWaiting)
	if err != nil {
		return err
	}
	releaseCtx, cancel := s.releaseContext(ctx)
	defer cancel()
	var errs []error
	if err := requestWorkerCancellations(releaseCtx, s.Queue, tasks); err != nil {
		errs = append(errs, err)
	}
	for _, task := range tasks {
		if err := s.cancelTask(releaseCtx, task, reason); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// SettleWorkerCancellationsByRunID drains exactly the requests committed by the workflow transition.
func (s *RunStopService) SettleWorkerCancellationsByRunID(ctx context.Context, runID, reason string) error {
	if s == nil || s.Queue == nil || s.Tasks == nil {
		return nil
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return nil
	}
	tasks, err := s.Tasks.ListCancellationRequestsByRunID(context.WithoutCancel(ctx), runID)
	if err != nil {
		return err
	}
	releaseCtx, cancel := s.releaseContext(ctx)
	defer cancel()
	var errs []error
	for _, task := range tasks {
		if err := s.cancelTask(releaseCtx, task, reason); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// HoldPendingWorkersByRunID moves pending jobs to held for a workflow run.
func (s *RunStopService) HoldPendingWorkersByRunID(ctx context.Context, runID, occurrenceID string) error {
	if s == nil || s.Queue == nil || s.Tasks == nil {
		return nil
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return nil
	}
	tasks, err := s.Tasks.ListByWorkflowRunID(ctx, runID, api.WorkerStatusPending, api.WorkerStatusHeld)
	if err != nil {
		return err
	}
	var errs []error
	for _, task := range tasks {
		if err := s.holdTask(ctx, task, occurrenceID); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// WithdrawPlannedWorkersByRunID withdraws unstarted planned workers for runID.
func (s *RunStopService) WithdrawPlannedWorkersByRunID(ctx context.Context, runID string) error {
	if s == nil {
		return nil
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return nil
	}
	if s.Records == nil {
		return nil
	}
	return s.withdrawPlannedRunWorkers(ctx, runID)
}

func (s *RunStopService) withdrawPlannedRunWorkers(ctx context.Context, runID string) error {
	workers, err := s.Records.ByWorkflowRun(ctx, runID)
	if err != nil {
		return err
	}
	var errs []error
	for _, w := range workers {
		if w.ClosedAt != "" {
			continue
		}
		actor := workerrecords.Actor{
			SessionID:   w.SessionID,
			Role:        workerrecords.RoleCoordinator,
			PrincipalID: w.SessionID,
		}
		rounds, rErr := s.Records.Rounds(ctx, actor, w.ID)
		if rErr != nil {
			errs = append(errs, rErr)
			continue
		}
		if len(rounds) > 0 {
			continue
		}
		op := workerrecords.Op{ID: "run_stop:" + runID + ":withdraw:" + w.ID}
		if _, cErr := s.Records.Close(ctx, actor, op, w.ID, workerrecords.CloseWithdrawn); cErr != nil {
			errs = append(errs, cErr)
		}
	}
	return errors.Join(errs...)
}

func (s *RunStopService) cancelTask(ctx context.Context, task api.WorkerTask, reason string) error {
	jobID := strings.TrimSpace(task.ID)
	if task.Status.IsTerminal() {
		return nil
	}
	if err := s.Queue.StopExecution(ctx, jobID); err != nil {
		if isWorkerReleaseTimeout(ctx, err) {
			slog.WarnContext(ctx, "fenced workflow worker did not exit within release timeout; poller will settle cancellation",
				"component", "worker", "job_id", jobID, "workflow_run_id", task.WorkflowRunID)
			return nil
		}
		return err
	}
	settleCtx := context.WithoutCancel(ctx)
	if current, ok := s.Tasks.Get(jobID); ok {
		task = *current
	}
	if task.Status.IsTerminal() {
		return nil
	}
	result := hostCancellationResult(settleCtx, task, reason, s.reports())
	if err := s.Queue.FinishCanceled(settleCtx, jobID, &result); err != nil {
		return err
	}
	report := *result.ChangeReport
	sessionID := strings.TrimSpace(task.ParentSessionID)
	if s.Cancellations != nil && sessionID != "" {
		return s.Cancellations.Append(settleCtx, sessionID, workeroutcomes.CancellationInput{
			JobID:          jobID,
			AgentType:      task.AgentType,
			ChildSessionID: task.ChildSessionID,
			Report:         report,
			Result:         result,
		})
	}
	return nil
}

func (s *RunStopService) releaseContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	timeout := defaultRunStopReleaseTimeout
	if s != nil && s.ReleaseTimeout > 0 {
		timeout = s.ReleaseTimeout
	}
	return context.WithTimeout(ctx, timeout)
}

func (s *RunStopService) holdTask(ctx context.Context, task api.WorkerTask, occurrenceID string) error {
	if task.Status != api.WorkerStatusPending && task.Status != api.WorkerStatusHeld {
		return nil
	}
	if task.Status == api.WorkerStatusPending {
		if err := s.Queue.Hold(ctx, task.ID); err != nil {
			return err
		}
	}
	sessionID := strings.TrimSpace(task.ParentSessionID)
	if s.Holds == nil || sessionID == "" {
		return nil
	}
	report := BuildChangeReport(ctx, task, s.reports())
	return s.Holds.Hold(ctx, sessionID, workerresults.HoldInput{
		JobID:          task.ID,
		AgentType:      task.AgentType,
		ChildSessionID: task.ChildSessionID,
		OccurrenceID:   occurrenceID,
		Report:         report,
	})
}

func (s *RunStopService) reports() ChangeReportDeps {
	if s == nil {
		return ChangeReportDeps{}
	}
	return s.Reports
}

var _ interface {
	CancelWorkersByRunID(ctx context.Context, runID, reason string) error
	SettleWorkerCancellationsByRunID(ctx context.Context, runID, reason string) error
	HoldPendingWorkersByRunID(ctx context.Context, runID, occurrenceID string) error
	WithdrawPlannedWorkersByRunID(ctx context.Context, runID string) error
} = (*RunStopService)(nil)

var (
	errDecisionMissing     = errors.New("pending decision not found")
	errDecisionJobMismatch = errors.New("pending decision belongs to another job")
	errDecisionChanged     = errors.New("pending decision changed before resolution")
)

// DecisionStateError distinguishes an unchanged decision on a non-suspended job.
type DecisionStateError struct {
	JobID  string
	Status string
}

func (e *DecisionStateError) Error() string {
	return fmt.Sprintf("worker %s is %s, not suspended for a decision", e.JobID, e.Status)
}

// DecisionResolver commits a decision answer and worker resume.
type DecisionResolver interface {
	Resolve(context.Context, api.WorkerDecisionRequest, api.Message) error
}

// SQLDecisionResolver resolves decisions in one database transaction.
type SQLDecisionResolver struct {
	messages   sessionstore.TranscriptRepository
	database   db.Handle
	queue      *SQLQueue
	onResolved func(ctx context.Context, expected api.WorkerDecisionRequest)
}

func NewSQLDecisionResolver(messages *sessionstore.Repositories, queue *SQLQueue) *SQLDecisionResolver {
	if messages == nil {
		return &SQLDecisionResolver{queue: queue}
	}
	return &SQLDecisionResolver{messages: messages.Transcript, database: messages.DB(), queue: queue}
}

// SetOnResolved attaches a post-commit observer when a pending decision is answered.
func (r *SQLDecisionResolver) SetOnResolved(fn func(ctx context.Context, expected api.WorkerDecisionRequest)) {
	if r != nil {
		r.onResolved = fn
	}
}

func (r *SQLDecisionResolver) Resolve(ctx context.Context, expected api.WorkerDecisionRequest, message api.Message) error {
	if r == nil || r.messages == nil || r.queue == nil || r.database == nil || r.database != r.queue.store.db {
		return fmt.Errorf("decision resolver not configured")
	}
	return r.resolve(ctx, expected, message)
}

func (r *SQLDecisionResolver) resolve(ctx context.Context, expected api.WorkerDecisionRequest, message api.Message) error {
	childSessionID := strings.TrimSpace(expected.ChildSessionID)
	jobID := strings.TrimSpace(expected.WorkerID)
	err := r.messages.AppendMessagesWith(ctx, childSessionID, func(tx *sql.Tx) ([]api.Message, error) {
		queries := db.New(tx)
		row, err := queries.GetWorkerDecision(ctx, childSessionID)
		if db.IsNoRows(err) {
			return nil, errDecisionMissing
		}
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(row.JobID) != jobID {
			return nil, errDecisionJobMismatch
		}
		var current api.WorkerDecisionRequest
		if err := json.Unmarshal([]byte(row.DecisionJson), &current); err != nil {
			return nil, fmt.Errorf("decode decision: %w", err)
		}
		if !reflect.DeepEqual(current, expected) {
			return nil, errDecisionChanged
		}
		resumed, err := queries.ResumeWorkerJobDecision(ctx, db.ResumeWorkerJobDecisionParams{
			ID:             jobID,
			ChildSessionID: db.NullString(childSessionID),
		})
		if err != nil {
			return nil, err
		}
		if resumed != 1 {
			job, loadErr := queries.GetWorkerJob(ctx, jobID)
			if loadErr != nil {
				return nil, loadErr
			}
			return nil, &DecisionStateError{JobID: jobID, Status: job.Status}
		}
		if err := queries.ClearWorkerOutcomeDelivery(ctx, jobID); err != nil {
			return nil, err
		}
		if err := r.queue.store.jobs.EnqueueJobEventTx(ctx, tx, r.queue.store.outbox, jobID); err != nil {
			return nil, err
		}
		if err := queries.DeleteWorkerDecision(ctx, childSessionID); err != nil {
			return nil, err
		}
		if err := owedresults.WithdrawQuestionTx(ctx, tx, jobID); err != nil {
			return nil, err
		}
		if strings.TrimSpace(current.DecisionID) != "" {
			if err := questionledgers.RecordDecisionTransitionTx(ctx, tx, current.DecisionID, questionledgers.DecisionAnswered, "", time.Now().UTC()); err != nil {
				return nil, err
			}
		}
		return []api.Message{message}, nil
	})
	if err != nil {
		return err
	}
	r.queue.store.notify()
	r.queue.PublishEnqueued(ctx, jobID)
	r.queue.NotifyRunnable()
	if r.onResolved != nil {
		r.onResolved(ctx, expected)
	}
	return nil
}
