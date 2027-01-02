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
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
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
		api.WorkerStatusUnsettledValues()...)
	if err != nil {
		return err
	}
	releaseCtx, cancel := s.releaseContext(ctx)
	defer cancel()
	var errs []error
	if err := requestWorkerCancellations(releaseCtx, s.Queue, tasks, workerrecords.NewStop(workerrecords.StopByHost, reason)); err != nil {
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

// ReportWorkersHeldByPause tells the coordinator which workers the pause of
// runID holds. The pause itself holds them.
func (s *RunStopService) ReportWorkersHeldByPause(ctx context.Context, runID, occurrenceID string) error {
	runID = strings.TrimSpace(runID)
	if s == nil || s.Tasks == nil || s.Holds == nil || runID == "" {
		return nil
	}
	tasks, err := s.Tasks.ListByWorkflowRunID(ctx, runID, api.WorkerStatusHeld)
	if err != nil {
		return err
	}
	var errs []error
	for _, task := range tasks {
		sessionID := strings.TrimSpace(task.ParentSessionID)
		if task.HoldReason != string(workerstate.HeldByPause) || sessionID == "" {
			continue
		}
		if err := s.Holds.Hold(ctx, sessionID, workerresults.HoldInput{
			JobID:          task.ID,
			AgentType:      task.AgentType,
			ChildSessionID: task.ChildSessionID,
			OccurrenceID:   occurrenceID,
			Report:         BuildChangeReport(ctx, task, s.reports()),
		}); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// WithdrawPlannedWorkersByRunID withdraws the workers of runID that never
// started. A run that ends withdraws them itself; this finishes the cleanup of
// a run that an older version ended.
func (s *RunStopService) WithdrawPlannedWorkersByRunID(ctx context.Context, runID string) error {
	runID = strings.TrimSpace(runID)
	if s == nil || s.Records == nil || runID == "" {
		return nil
	}
	return s.Records.WithdrawPlannedOfRun(ctx, runID)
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
	stoppable := jobstate.StoppableFromTask(&task)
	current, ok, err := readTaskForStop(settleCtx, s.Tasks, jobID)
	if err != nil {
		return err
	}
	if ok {
		stoppable = current
	}
	if stoppable.Status.IsTerminal() {
		return nil
	}
	result := hostCancellationResultForStop(settleCtx, stoppable, reason, s.reports())
	if err := s.Queue.FinishCanceled(settleCtx, jobID, &result); err != nil {
		return err
	}
	report := *result.ChangeReport
	sessionID := strings.TrimSpace(stoppable.ParentSessionID)
	if s.Cancellations != nil && sessionID != "" {
		return s.Cancellations.Append(settleCtx, sessionID, workeroutcomes.CancellationInput{
			JobID:          jobID,
			AgentType:      stoppable.AgentType,
			ChildSessionID: stoppable.ChildSessionID,
			Report:         report,
			Result:         result,
		})
	}
	return nil
}

func (s *RunStopService) releaseContext(ctx context.Context) (context.Context, context.CancelFunc) {
	timeout := defaultRunStopReleaseTimeout
	if s != nil && s.ReleaseTimeout > 0 {
		timeout = s.ReleaseTimeout
	}
	return workerReleaseContext(ctx, timeout)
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
	ReportWorkersHeldByPause(ctx context.Context, runID, occurrenceID string) error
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
	childSessionID := strings.TrimSpace(expected.ChildSessionID)
	err := r.messages.AppendMessagesWith(ctx, childSessionID, func(tx *sql.Tx) ([]api.Message, error) {
		return []api.Message{message}, r.answerTx(ctx, tx, expected)
	})
	if err != nil {
		return err
	}
	r.announce(ctx, expected)
	return nil
}

// resolveTx answers the decision in the caller's transaction. announce follows
// its commit.
func (r *SQLDecisionResolver) resolveTx(ctx context.Context, tx *sql.Tx, expected api.WorkerDecisionRequest, message api.Message) error {
	if err := r.answerTx(ctx, tx, expected); err != nil {
		return err
	}
	return r.messages.AppendMessagesTx(ctx, tx, strings.TrimSpace(expected.ChildSessionID), message)
}

// answerTx closes the decision, if it is still the expected one, and requeues
// its worker.
func (r *SQLDecisionResolver) answerTx(ctx context.Context, tx *sql.Tx, expected api.WorkerDecisionRequest) error {
	childSessionID := strings.TrimSpace(expected.ChildSessionID)
	jobID := strings.TrimSpace(expected.WorkerID)
	queries := db.New(tx)
	row, err := queries.GetWorkerDecision(ctx, childSessionID)
	if db.IsNoRows(err) {
		return errDecisionMissing
	}
	if err != nil {
		return err
	}
	if strings.TrimSpace(row.JobID) != jobID {
		return errDecisionJobMismatch
	}
	var current api.WorkerDecisionRequest
	if err := json.Unmarshal([]byte(row.DecisionJson), &current); err != nil {
		return fmt.Errorf("decode decision: %w", err)
	}
	if !reflect.DeepEqual(current, expected) {
		return errDecisionChanged
	}
	resumed, err := queries.ResumeWorkerJobDecision(ctx, db.ResumeWorkerJobDecisionParams{
		ID:             jobID,
		ChildSessionID: db.NullString(childSessionID),
	})
	if err != nil {
		return err
	}
	if resumed != 1 {
		job, loadErr := queries.GetWorkerJob(ctx, jobID)
		if loadErr != nil {
			return loadErr
		}
		return &DecisionStateError{JobID: jobID, Status: job.Status}
	}
	if err := r.queue.store.jobs.EnqueueJobEventTx(ctx, tx, r.queue.store.outbox, jobID); err != nil {
		return err
	}
	if err := queries.DeleteWorkerDecision(ctx, childSessionID); err != nil {
		return err
	}
	if err := owedresults.WithdrawQuestionTx(ctx, tx, jobID); err != nil {
		return err
	}
	if err := questionledgers.RecordDecisionTransitionTx(ctx, tx, current.DecisionID, questionledgers.DecisionAnswered, time.Now().UTC()); err != nil {
		return err
	}
	return nil
}

// announce wakes what waits for the committed answer.
func (r *SQLDecisionResolver) announce(ctx context.Context, expected api.WorkerDecisionRequest) {
	r.queue.store.notify()
	r.queue.PublishEnqueued(ctx, strings.TrimSpace(expected.WorkerID))
	r.queue.NotifyRunnable()
	if r.onResolved != nil {
		r.onResolved(ctx, expected)
	}
}
