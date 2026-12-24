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

func (q *SQLQueue) enqueueAdmitted(ctx context.Context, projectID string, task api.WorkerTask) (string, error) {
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
	if err := q.store.InsertTask(ctx, task); err != nil {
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
	if task.ID == "" {
		task.ID = uuid.NewString()
	}
	if task.EffectiveScope().IsWrite() && strings.TrimSpace(task.OverlayID) == "" {
		task.OverlayID = task.ID
	}
	return nil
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
			admitted, recErr := q.store.records.AdmittedBySettlement(ctx, task.ID)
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
	requested, err := q.fence(fenceCtx, jobID, fenceJobTx)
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

// RequestCancellation records a stop and fences claims and execution outcomes
// in one transaction, before anything is joined or interrupted.
func (q *SQLQueue) RequestCancellation(ctx context.Context, jobID string, stop workerrecords.Stop) (bool, error) {
	return q.fence(ctx, jobID, func(ctx context.Context, queries *db.Queries, jobID, at string) (bool, error) {
		return workerrecords.RecordStopTx(ctx, queries, jobID, stop, at)
	})
}

func (q *SQLQueue) fence(ctx context.Context, jobID string, record func(ctx context.Context, queries *db.Queries, jobID, at string) (bool, error)) (bool, error) {
	var won bool
	err := q.Branches.retryOnFullDisk(func() error {
		return q.store.inTx(ctx, func(queries *db.Queries, _ *sql.Tx) (err error) {
			won, err = record(ctx, queries, jobID, timelayout.Format(time.Now().UTC()))
			return err
		})
	})
	return won, err
}

// fenceJobTx fences a job for the stop already recorded for it. Without one the
// host itself ends the job.
func fenceJobTx(ctx context.Context, queries *db.Queries, jobID, at string) (bool, error) {
	stop, err := workerrecords.ReadJobStop(ctx, queries, jobID)
	if err != nil {
		return false, err
	}
	if stop == nil {
		return workerrecords.RecordStopTx(ctx, queries, jobID, workerrecords.NewStop(workerrecords.StopByHost, ""), at)
	}
	n, err := queries.RequestWorkerCancellation(ctx, db.RequestWorkerCancellationParams{ID: jobID, RequestedAt: db.NullString(at)})
	return n == 1, err
}

// requestWorkerStopByJob handles a stop that raced with the settlement of
// jobID. If jobID admitted a next round, the stop is recorded for the worker's
// unsettled round, whose job ID it returns. Otherwise raced is false and
// nothing is recorded.
func requestWorkerStopByJob(ctx context.Context, q *SQLQueue, jobID string, stop workerrecords.Stop) (unsettledJobID string, raced bool, err error) {
	err = q.Branches.retryOnFullDisk(func() error {
		return q.store.inTx(ctx, func(queries *db.Queries, _ *sql.Tx) error {
			round, err := queries.GetWorkerRoundByJob(ctx, jobID)
			if db.IsNoRows(err) {
				return nil
			}
			if err != nil {
				return err
			}
			if !round.NextRound.Valid {
				return nil
			}
			raced = true
			unsettled, err := queries.GetUnsettledWorkerRound(ctx, round.WorkerID)
			if db.IsNoRows(err) {
				return nil
			}
			if err != nil {
				return err
			}
			unsettledJobID = unsettled.JobID
			_, err = workerrecords.RecordStopTx(ctx, queries, unsettled.JobID, stop, timelayout.Format(time.Now().UTC()))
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
			won, err = fenceJobTx(ctx, queries, claimed.ID, timelayout.Format(time.Now().UTC()))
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
		stop, err := workerrecords.ReadJobStop(ctx, q.store.queries, jobID)
		if err != nil {
			return false, err
		}
		reason := ""
		if stop != nil {
			reason = stop.Reason
		}
		stopped := hostCancellationResult(ctx, *task, reason, deps)
		result = &stopped
	} else if result.ChangeReport == nil {
		report := BuildChangeReport(ctx, *task, deps)
		result.ChangeReport = &report
	}
	q.Branches.recordStoppedChanges(ctx, task, kept, result)
	recovered, err := q.Branches.releaseStoppedRuntime(ctx, task)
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
