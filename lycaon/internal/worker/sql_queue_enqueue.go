package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// Enqueue adds a worker task.
func (q *SQLQueue) Enqueue(ctx context.Context, task api.WorkerTask) (string, error) {
	return q.EnqueueWithProjectID(ctx, "", task)
}

// EnqueueWithProjectID enqueues a task scoped to a project id.
func (q *SQLQueue) EnqueueWithProjectID(ctx context.Context, projectID string, task api.WorkerTask) (string, error) {
	var jobID string
	err := q.WithTaskAdmission(ctx, task, func() error {
		var enqueueErr error
		jobID, enqueueErr = q.enqueueAdmitted(ctx, projectID, task)
		return enqueueErr
	})
	return jobID, err
}

// EnqueueWith adds a job and runs record before it in one transaction. A call
// whose job exists records nothing.
func (q *SQLQueue) EnqueueWith(ctx context.Context, task api.WorkerTask, record func(tx *sql.Tx) error) (string, error) {
	var jobID string
	err := q.WithTaskAdmission(ctx, task, func() (err error) {
		jobID, err = q.enqueueAdmitted(ctx, "", task, record)
		return err
	})
	return jobID, err
}

func (q *SQLQueue) enqueueAdmitted(ctx context.Context, projectID string, task api.WorkerTask, record ...func(tx *sql.Tx) error) (string, error) {
	if current, ok := q.idempotentTask(ctx, task); ok {
		err := compareTaskReceipt(current, task)
		if err == nil && current.Status == api.WorkerStatusPending {
			q.NotifyRunnable()
		}
		return current.ID, err
	}
	if err := q.PrepareEnqueue(ctx, projectID, &task); err != nil {
		return "", err
	}
	if err := q.store.InsertTask(ctx, task, record...); err != nil {
		if current, ok := q.idempotentTask(ctx, task); ok {
			receiptErr := compareTaskReceipt(current, task)
			if receiptErr == nil && current.Status == api.WorkerStatusPending {
				q.NotifyRunnable()
			}
			return current.ID, receiptErr
		}
		return "", err
	}
	q.changes.board(ctx, task, task.ProjectID)
	q.NotifyRunnable()
	return task.ID, nil
}

func (q *SQLQueue) idempotentTask(ctx context.Context, task api.WorkerTask) (*api.WorkerTask, bool) {
	if strings.TrimSpace(task.ParentSessionID) == "" || strings.TrimSpace(task.SourceToolCallID) == "" {
		return nil, false
	}
	current, err := q.reads.TaskReceipt(ctx, task.ParentSessionID, task.SourceToolCallID)
	return current, err == nil && current != nil
}

func compareTaskReceipt(current *api.WorkerTask, proposed api.WorkerTask) error {
	if current != nil && current.SourceArgsDigest == proposed.SourceArgsDigest && proposed.SourceArgsDigest != "" {
		return nil
	}
	return fmt.Errorf("task tool call %s was already used for different arguments", proposed.SourceToolCallID)
}

// PrepareEnqueue applies queue invariants without writing.
func (q *SQLQueue) PrepareEnqueue(ctx context.Context, projectID string, task *api.WorkerTask) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if task == nil {
		return fmt.Errorf("worker task required")
	}
	q.mu.Lock()
	defaultTarget := q.defaultTarget
	q.mu.Unlock()
	if task.ExecutionTarget == "" {
		task.ExecutionTarget = defaultTarget
	}
	scope := enqueueScope(projectID, task)
	if err := ApplyEnqueueDefaults(task, scope, DefaultWorkersConfig()); err != nil {
		return err
	}
	if err := q.checkAdmission(ctx, task); err != nil {
		return err
	}
	if task.ID == "" {
		task.ID = uuid.NewString()
	}
	if task.EffectiveScope().IsWrite() && strings.TrimSpace(task.OverlayID) == "" {
		task.OverlayID = task.ID
	}
	return nil
}

// checkAdmission refuses a job whose prerequisites or workflow do not admit it.
func (q *SQLQueue) checkAdmission(ctx context.Context, task *api.WorkerTask) error {
	if err := validatePrerequisites(ctx, *task, q.reads.Get); err != nil {
		return err
	}
	if task.WorkflowRunID != "" {
		// Workflow tasks require a runnable-state source.
		if q.workflowRuns == nil || q.workflowRuns.Runs == nil {
			return fmt.Errorf("worker queue: workflow run checker required for workflow-bound task %s", task.WorkflowRunID)
		}
		if err := q.workflowRuns.Runs.AssertRunnable(ctx, task.WorkflowRunID); err != nil {
			return err
		}
		if task.WorkflowPhase != "" {
			if q.workflowRuns.Tasks == nil {
				return fmt.Errorf("worker queue: workflow task admission required for phase-bound task %s", task.WorkflowPhase)
			}
			if err := q.workflowRuns.Tasks.AssertWorkerTask(ctx, task); err != nil {
				return err
			}
		}
	}
	return nil
}

// AlreadyStartedError names the job an earlier call with the same identity and
// arguments started.
type AlreadyStartedError struct{ Task api.WorkerTask }

func (e *AlreadyStartedError) Error() string {
	return "tool call already started job " + e.Task.ID
}

func (q *SQLQueue) started(ctx context.Context, task api.WorkerTask) error {
	prior, ok := q.idempotentTask(ctx, task)
	if !ok {
		return nil
	}
	if err := compareTaskReceipt(prior, task); err != nil {
		return err
	}
	return &AlreadyStartedError{Task: *prior}
}

// CommitStart runs write in one transaction while the session admits work, and
// wakes claimers once it has committed. write inserts the prepared task with
// InsertTaskTx.
func (q *SQLQueue) CommitStart(ctx context.Context, task api.WorkerTask, write func(tx *sql.Tx) error) error {
	return q.WithTaskAdmission(ctx, task, func() error {
		if err := q.started(ctx, task); err != nil {
			return err
		}
		if err := q.checkAdmission(ctx, &task); err != nil {
			return err
		}
		if err := q.store.inTx(ctx, func(_ *db.Queries, tx *sql.Tx) error { return write(tx) }); err != nil {
			if prior := q.started(ctx, task); prior != nil {
				return prior
			}
			return err
		}
		q.changes.board(ctx, task, task.ProjectID)
		q.NotifyRunnable()
		return nil
	})
}

// CheckStart refuses a prepared job whose prerequisites or workflow no longer
// admit it. The caller holds the session's admission.
func (q *SQLQueue) CheckStart(ctx context.Context, task api.WorkerTask) error {
	return q.checkAdmission(ctx, &task)
}

// InsertTaskTx adds a prepared task to the caller's transaction.
func (q *SQLQueue) InsertTaskTx(ctx context.Context, tx *sql.Tx, task api.WorkerTask) error {
	if err := insertTask(ctx, tx, q.store.queries.WithTx(tx), task, false); err != nil {
		return err
	}
	return q.store.emitJobTx(ctx, tx, task.ID)
}

// PublishEnqueued refreshes projections and wakes claimers.
func (q *SQLQueue) PublishEnqueued(ctx context.Context, jobID string) {
	q.changes.byID(ctx, jobID)
	q.NotifyRunnable()
}

// ClaimNext claims the next pending job when under the running cap.
func (q *SQLQueue) ClaimNext(ctx context.Context, req ClaimRequest) (*api.WorkerTask, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	q.mu.Lock()
	maxRunning := q.maxRunning
	q.mu.Unlock()
	for {
		task, err := q.store.ClaimNext(ctx, req, maxRunning, q)
		if err != nil {
			return nil, err
		}
		if task == nil {
			return nil, fmt.Errorf("worker queue: claim returned no task")
		}
		if q.store.settlementCheck != nil && q.store.records != nil {
			_, admitted, recErr := q.store.records.SettlementRoundStartedBy(ctx, task.ID)
			if recErr != nil {
				if _, retryErr := q.Retry(ctx, task, &claimAdmissionError{err: recErr}); retryErr != nil {
					return nil, errors.Join(recErr, fmt.Errorf("retry continuation claim after record error: %w", retryErr))
				}
				continue
			}
			if admitted {
				refusal, checkErr := recheckContinuationAdmission(ctx, q.store, task)
				if checkErr != nil {
					if _, retryErr := q.Retry(ctx, task, &claimAdmissionError{err: checkErr}); retryErr != nil {
						return nil, errors.Join(checkErr, fmt.Errorf("retry refused continuation claim: %w", retryErr))
					}
					continue
				}
				if refusal != "" {
					if _, failErr := q.Fail(ctx, task, &ClaimRefusalError{Refusal: refusal}); failErr != nil {
						return nil, fmt.Errorf("fail refused continuation claim: %w", failErr)
					}
					continue
				}
			}
		}
		q.changes.board(ctx, *task, task.ProjectID)
		return task, nil
	}
}

func recheckContinuationAdmission(ctx context.Context, store *SQLStore, task *api.WorkerTask) (api.WorkerRoundNextRefused, error) {
	if store == nil || store.records == nil {
		return "", nil
	}
	round, ok, err := store.records.RoundByJob(ctx, task.ID)
	if err != nil || !ok {
		return "", err
	}
	scope := task.EffectiveScope()
	return store.settlementCheck(ctx, SettlementAdmissionRequest{
		ParentSessionID: task.ParentSessionID,
		ChildSessionID:  task.ChildSessionID,
		ProjectID:       task.ProjectID,
		WorkerID:        round.WorkerID,
		ScopeMode:       string(scope.Mode),
		WritePaths:      append([]string(nil), scope.Paths...),
		WorkflowRunID:   task.WorkflowRunID,
	})
}

// Cancel aborts or settles a canceled worker.
func (q *SQLQueue) Cancel(ctx context.Context, jobID string, result *api.WorkerResult) error {
	_, err := q.CancelTransition(ctx, jobID, result, nil)
	return err
}

// CancelTransition aborts or settles a canceled worker and reports whether this
// call won the cancellation transition.
func (q *SQLQueue) CancelTransition(ctx context.Context, jobID string, result *api.WorkerResult, abort *workerrecords.JobAbort) (bool, error) {
	if err := q.StopExecution(ctx, jobID); err != nil {
		return false, err
	}
	return finishCanceledTransition(ctx, q, jobID, result, abort)
}

// StopExecution retains the workspace until runtime has released it.
func (q *SQLQueue) StopExecution(ctx context.Context, jobID string) error {
	task, ok := q.reads.Get(jobID) //nolint:contextcheck // Get has internal sqlQueueGetTimeout
	if !ok {
		return fmt.Errorf("job not found: %s", jobID)
	}
	if task.Status.IsTerminal() {
		return nil
	}
	fenceCtx, cancel := cancellationFenceContext(ctx)
	defer cancel()
	requested, err := q.RequestCancellation(fenceCtx, jobID)
	if err != nil {
		return &cancellationFenceError{err: err}
	}
	if !requested {
		return nil
	}
	// Re-read after fencing: a pending task may have been claimed meanwhile.
	task, ok = q.reads.Get(jobID) //nolint:contextcheck // Get has internal sqlQueueGetTimeout
	if !ok {
		return fmt.Errorf("job not found: %s", jobID)
	}
	var interruptErr error
	if task.ChildSessionID != "" || task.Status.IsStartedUnsettled() {
		q.mu.Lock()
		onCancel := q.onRunningCancel
		q.mu.Unlock()
		if onCancel != nil {
			interruptErr = onCancel(ctx, jobID)
		}
	}
	if interruptErr != nil {
		return interruptErr
	}
	return nil
}

// RequestCancellation durably fences claims and execution outcomes before joining runtime.
// When the job is fenced in this transaction and belongs to a worker round,
// the stop is recorded on the worker's row in the same transaction so
// settlement cannot admit a successor round.
func (q *SQLQueue) RequestCancellation(ctx context.Context, jobID string) (bool, error) {
	var won bool
	err := q.Branches.retryOnFullDisk(func() error {
		return q.store.inTx(ctx, func(queries *db.Queries, _ *sql.Tx) error {
			now := timelayout.Format(time.Now().UTC())
			n, err := queries.RequestWorkerCancellation(ctx, db.RequestWorkerCancellationParams{
				ID: jobID, RequestedAt: db.NullString(now),
			})
			if err != nil {
				return err
			}
			won = n == 1
			if !won {
				return nil
			}
			round, rErr := queries.GetWorkerRoundByJob(ctx, jobID)
			if db.IsNoRows(rErr) {
				return nil
			}
			if rErr != nil {
				return rErr
			}
			_, err = queries.SetWorkerStopRequested(ctx, db.SetWorkerStopRequestedParams{
				RequestedAt: now,
				ID:          round.WorkerID,
			})
			return err
		})
	})
	return won, err
}

// requestWorkerStopByJob handles a cancellation that raced with settlement of
// jobID: if jobID settled and admitted a next round, it records stop_requested_at
// on the worker row, fences the worker's current unsettled round in the same
// transaction, and returns that unsettled round's job ID. If jobID did not
// admit a next round, raced is false and the worker row is untouched.
func requestWorkerStopByJob(ctx context.Context, q *SQLQueue, jobID string) (unsettledJobID string, raced bool, err error) {
	err = q.Branches.retryOnFullDisk(func() error {
		return q.store.inTx(ctx, func(queries *db.Queries, _ *sql.Tx) error {
			round, rErr := queries.GetWorkerRoundByJob(ctx, jobID)
			if db.IsNoRows(rErr) {
				return nil
			}
			if rErr != nil {
				return rErr
			}
			if !round.NextRound.Valid {
				return nil
			}
			raced = true
			now := timelayout.Format(time.Now().UTC())
			if _, err := queries.SetWorkerStopRequested(ctx, db.SetWorkerStopRequestedParams{
				RequestedAt: now,
				ID:          round.WorkerID,
			}); err != nil {
				return err
			}
			unsettled, uErr := queries.GetUnsettledWorkerRound(ctx, round.WorkerID)
			if db.IsNoRows(uErr) {
				return nil
			}
			if uErr != nil {
				return uErr
			}
			unsettledJobID = unsettled.JobID
			_, err := queries.RequestWorkerCancellation(ctx, db.RequestWorkerCancellationParams{
				ID: unsettled.JobID, RequestedAt: db.NullString(now),
			})
			return err
		})
	})
	return unsettledJobID, raced, err
}

// RequestClaimCancellation preserves a stopped attempt when runtime cleanup must be retried.
func (q *SQLQueue) RequestClaimCancellation(ctx context.Context, claimed *api.WorkerTask) (bool, error) {
	if claimed == nil || claimed.ClaimToken == "" {
		return false, fmt.Errorf("claimed worker task required")
	}
	var won bool
	err := q.Branches.retryOnFullDisk(func() error {
		return q.store.inTx(ctx, func(queries *db.Queries, _ *sql.Tx) error {
			job, err := queries.GetWorkerJob(ctx, claimed.ID)
			if db.IsNoRows(err) {
				return nil
			}
			if err != nil {
				return err
			}
			if api.WorkerStatus(job.Status) != api.WorkerStatusRunning || db.StringFromNull(job.ClaimToken) != claimed.ClaimToken || job.CancelRequestedAt.Valid {
				return nil
			}
			n, err := queries.RequestWorkerCancellation(ctx, db.RequestWorkerCancellationParams{
				ID: claimed.ID, RequestedAt: db.NullString(timelayout.Format(time.Now().UTC())),
			})
			won = n == 1
			return err
		})
	})
	return won, err
}

// FinishCanceled records cancellation after execution exits and its runtime settled.
func (q *SQLQueue) FinishCanceled(ctx context.Context, jobID string, result *api.WorkerResult) error {
	_, err := finishCanceledTransition(ctx, q, jobID, result, nil)
	return err
}

// finishCanceledTransition settles a stopped round. What it changed is published while its view is
// held, so the changes stay with its result; then the runtime is released and the result recorded.
func finishCanceledTransition(ctx context.Context, q *SQLQueue, jobID string, result *api.WorkerResult, abort *workerrecords.JobAbort) (bool, error) {
	task, ok, err := q.reads.ReadTask(ctx, jobID)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, fmt.Errorf("job not found: %s", jobID)
	}
	if task.Status.IsTerminal() {
		return false, nil
	}
	kept, err := q.Branches.keepStoppedChanges(ctx, task)
	if err != nil {
		return false, err
	}
	q.mu.Lock()
	deps := q.cancelReports
	q.mu.Unlock()
	if result == nil {
		reason, err := q.store.queries.GetWorkerStopReasonByJob(ctx, jobID)
		if err != nil && !db.IsNoRows(err) {
			return false, err
		}
		if result, err = cancellationResultForJob(ctx, q.reads, jobID, reason, deps); err != nil {
			return false, err
		}
	} else if result.ChangeReport == nil {
		report := BuildChangeReport(ctx, *task, deps)
		result.ChangeReport = &report
	}
	q.Branches.recordStoppedChanges(ctx, task, kept, result)
	recovered, err := q.Branches.releaseStoppedRuntime(ctx, task, kept)
	if err != nil {
		return false, err
	}
	q.Branches.recordRecoveredChanges(ctx, task, recovered, result)
	return commitCanceled(ctx, q, task, result, kept.checkpointID, abort)
}

// ReleaseAdmitted makes a job enqueued held claimable once its worker round
// is recorded. A job already released or canceled is left as it is.
func (q *SQLQueue) ReleaseAdmitted(ctx context.Context, jobID string) error {
	released, err := q.store.ReleaseAdmittedJob(ctx, jobID)
	if err != nil || !released {
		return err
	}
	q.NotifyRunnable()
	q.changes.byID(ctx, jobID)
	return nil
}

// Hold moves a pending job to held without terminating it.
func (q *SQLQueue) Hold(ctx context.Context, jobID string) error {
	task, ok := q.reads.Get(jobID) //nolint:contextcheck // Get has internal sqlQueueGetTimeout
	if !ok {
		return fmt.Errorf("job not found: %s", jobID)
	}
	if task.Status != api.WorkerStatusPending {
		return nil
	}
	held, err := q.store.HoldJob(ctx, jobID)
	if err != nil {
		return err
	}
	if held {
		q.changes.byID(ctx, jobID)
	}
	return nil
}

func commitCanceled(ctx context.Context, q *SQLQueue, task *api.WorkerTask, result *api.WorkerResult, checkpointID string, abort *workerrecords.JobAbort) (bool, error) {
	var won bool
	var next settlementOutcome
	if err := q.Branches.retryOnFullDisk(func() (err error) {
		won, next, err = q.store.cancelJob(ctx, task.ID, result, checkpointID, abort)
		return err
	}); err != nil {
		return false, err
	}
	if !won {
		return false, nil
	}
	if checkpointID == "" {
		q.Branches.destroyWorkerWorkspace(ctx, task)
	}
	q.changes.byID(ctx, task.ID)
	if next.nextJobID != "" {
		q.changes.byID(ctx, next.nextJobID)
	}
	q.outcomes.raise()
	return true, nil
}
