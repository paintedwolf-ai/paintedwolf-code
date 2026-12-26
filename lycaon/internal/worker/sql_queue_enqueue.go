package worker

import (
	"context"
	"database/sql"
	"fmt"
	"github.com/lycaon/lycaon/internal/timelayout"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/internal/workspace"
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
	q.changes.board(ctx, task)
	q.NotifyRunnable()
	return task.ID, nil
}

func (q *SQLQueue) idempotentTask(ctx context.Context, task api.WorkerTask) (*api.WorkerTask, bool) {
	if strings.TrimSpace(task.ParentSessionID) == "" || strings.TrimSpace(task.SourceToolCallID) == "" {
		return nil, false
	}
	current, err := q.TaskReceipt(ctx, task.ParentSessionID, task.SourceToolCallID)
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
	if err := validatePrerequisites(ctx, *task, q.Get); err != nil {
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
	task, err := q.store.ClaimNext(ctx, req, maxRunning, q)
	if err != nil {
		return nil, err
	}
	if task == nil {
		return nil, fmt.Errorf("worker queue: claim returned no task")
	}
	q.changes.board(ctx, *task)
	return task, nil
}

// Cancel aborts or settles a canceled worker.
func (q *SQLQueue) Cancel(ctx context.Context, jobID string, result *api.WorkerResult) error {
	if err := q.StopExecution(ctx, jobID); err != nil {
		return err
	}
	return q.FinishCanceled(ctx, jobID, result)
}

// readForStop also gives the readable part of a damaged job, which no other read ever makes whole.
func readForStop(ctx context.Context, queue WorkerQueue, jobID string) (*api.WorkerTask, bool, error) {
	task, ok, err := queue.ReadTask(ctx, jobID)
	readable, err := jobstate.Readable(task, err)
	return readable, ok || (err == nil && readable != nil), err
}

// StopExecution retains the workspace until runtime has released it.
func (q *SQLQueue) StopExecution(ctx context.Context, jobID string) error {
	task, ok, err := readForStop(context.WithoutCancel(ctx), q, jobID)
	if err != nil {
		return &cancellationFenceError{err: err}
	}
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
	task, ok, err = readForStop(context.WithoutCancel(ctx), q, jobID)
	if err != nil {
		return &unfinishedStopError{err: err}
	}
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
		return &unfinishedStopError{err: interruptErr}
	}
	return nil
}

// RequestCancellation durably fences claims and execution outcomes before joining runtime.
func (q *SQLQueue) RequestCancellation(ctx context.Context, jobID string) (bool, error) {
	var n int64
	err := q.Branches.retryOnFullDisk(func() (err error) {
		n, err = q.store.queries.RequestWorkerCancellation(ctx, db.RequestWorkerCancellationParams{
			ID: jobID, RequestedAt: db.NullString(timelayout.Format(time.Now().UTC())),
		})
		return err
	})
	return n == 1, err
}

// RequestClaimCancellation preserves a stopped attempt when runtime cleanup must be retried.
func (q *SQLQueue) RequestClaimCancellation(ctx context.Context, claimed *api.WorkerTask) (bool, error) {
	if claimed == nil || claimed.ClaimLease.ClaimToken == "" {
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
			if api.WorkerStatus(job.Status) != api.WorkerStatusRunning || db.StringFromNull(job.ClaimToken) != claimed.ClaimLease.ClaimToken || job.CancelRequestedAt.Valid {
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
//
// What the round changed is published while its view is held, so the changes stay with its result; then
// the runtime is released and the end recorded.
func (q *SQLQueue) FinishCanceled(ctx context.Context, jobID string, result *api.WorkerResult) error {
	task, ok, err := readForStop(context.WithoutCancel(ctx), q, jobID)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("job not found: %s", jobID)
	}
	if task.Status.IsTerminal() {
		return nil
	}
	kept, err := q.Branches.keepStoppedChanges(ctx, task)
	if err != nil {
		return err
	}
	if result == nil {
		q.mu.Lock()
		deps := q.cancelReports
		q.mu.Unlock()
		if result, err = cancellationResultForJob(ctx, q, jobID, deps); err != nil {
			return err
		}
	}
	nothingKept := !kept.any()
	rel, err := q.Branches.releaseStoppedRuntime(ctx, task, kept)
	if err != nil {
		return err
	}
	if rel.Files == workspace.StoppedFilesRecovery && rel.RecoveryRecord != "" {
		// Files moved to a recovery record do not stay unsaved in the workspace,
		// but the result still names the recovery record so the user can find them.
		kept.unsaved = nil
		kept.recoveryRecord = rel.RecoveryRecord
	}
	var won bool
	if err := q.Branches.retryOnFullDisk(func() (err error) {
		won, err = q.store.CancelJob(ctx, jobID, result, kept)
		return err
	}); err != nil || !won {
		return err
	}
	if nothingKept {
		q.Branches.destroyWorkerWorkspace(ctx, task)
	}
	q.changes.board(ctx, *task)
	return nil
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
	task, ok, err := q.ReadTask(ctx, jobID)
	if err != nil {
		return err
	}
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
		q.changes.board(ctx, *task)
	}
	return nil
}
