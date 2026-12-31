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
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/worker/taskbrief"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// Enqueue adds a worker task.
func (q *SQLQueue) Enqueue(ctx context.Context, task api.WorkerTask) (string, error) {
	return q.EnqueueWithProjectID(ctx, "", task)
}

// EnqueueWithProjectID enqueues a task scoped to a project id.
func (q *SQLQueue) EnqueueWithProjectID(ctx context.Context, projectID string, task api.WorkerTask) (string, error) {
	stored, err := q.EnqueueWithTx(ctx, projectID, task, func(ctx context.Context, prepared api.WorkerTask, _ TxJobHooks) (string, error) {
		return prepared.ID, q.store.InsertTask(ctx, prepared)
	})
	return stored.ID, err
}

// EnqueueWithTx runs queue admission and preparation, then lets write insert
// the task row and stage its outbox event inside the caller's SQL transaction
// alongside worker and round records. Outbox delivery notifications, board
// notifications, and worker wakeups run after write commits.
// When the call's receipt already exists (on entry or after a losing write),
// EnqueueWithTx skips write and returns the actual stored task without staging
// an extra event.
func (q *SQLQueue) EnqueueWithTx(
	ctx context.Context,
	projectID string,
	task api.WorkerTask,
	write func(ctx context.Context, prepared api.WorkerTask, hooks TxJobHooks) (string, error),
) (api.WorkerTask, error) {
	var stored api.WorkerTask
	admitted := false
	err := q.WithTaskAdmission(ctx, task, func() error {
		admitted = true
		current, ok, err := q.idempotentTask(ctx, task)
		if err != nil {
			return err
		}
		if ok {
			err := compareTaskReceipt(current, task)
			if err == nil && current.Status == api.WorkerStatusPending {
				q.NotifyRunnable()
			}
			stored = *current
			return err
		}
		if err := q.PrepareEnqueue(ctx, projectID, &task); err != nil {
			return err
		}
		hooks := TxJobHooks{
			Insert: func(ctx context.Context, tx *sql.Tx) error {
				return insertTask(ctx, q.store.queries.WithTx(tx), task)
			},
			Announce: func(ctx context.Context, tx *sql.Tx) error {
				return q.store.emitJobTx(ctx, tx, task.ID)
			},
		}
		id, err := write(ctx, task, hooks)
		if err != nil {
			current, ok, lookupErr := q.idempotentTask(ctx, task)
			if lookupErr != nil {
				return errors.Join(err, lookupErr)
			}
			if ok {
				receiptErr := compareTaskReceipt(current, task)
				if receiptErr == nil && current.Status == api.WorkerStatusPending {
					q.NotifyRunnable()
				}
				stored = *current
				return receiptErr
			}
			return err
		}
		task.ID = id
		stored = task
		q.store.notify()
		q.changes.board(ctx, task, task.ProjectID)
		q.NotifyRunnable()
		return nil
	})
	if !admitted && errors.Is(err, tree.ErrChatRead) && !errors.Is(err, sessionstore.ErrSessionNotFound) {
		return stored, runstate.NotWritten(err)
	}
	return stored, err
}

func (q *SQLQueue) idempotentTask(ctx context.Context, task api.WorkerTask) (*api.WorkerTask, bool, error) {
	if strings.TrimSpace(task.ParentSessionID) == "" || strings.TrimSpace(task.SourceCall.ID) == "" {
		return nil, false, nil
	}
	current, err := q.reads.TaskReceipt(ctx, task.ParentSessionID, task.SourceCall.ID)
	if err != nil {
		return nil, false, err
	}
	return current, current != nil, nil
}

func compareTaskReceipt(current *api.WorkerTask, proposed api.WorkerTask) error {
	if current != nil && current.SourceCall.ArgsDigest == proposed.SourceCall.ArgsDigest && proposed.SourceCall.ArgsDigest != "" {
		return nil
	}
	return fmt.Errorf("task tool call %s was already used for different arguments", proposed.SourceCall.ID)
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
	scope := taskbrief.EnqueueScope(projectID, task)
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
			return runstate.NotWritten(err)
		}
		if task.WorkflowPhase != "" {
			if q.workflowRuns.Tasks == nil {
				return fmt.Errorf("worker queue: workflow task admission required for phase-bound task %s", task.WorkflowPhase)
			}
			if err := q.workflowRuns.Tasks.AssertWorkerTask(ctx, task); err != nil {
				return runstate.NotWritten(err)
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
	q.changes.board(ctx, *task, task.ProjectID)
	return task, nil
}

// Cancel aborts or settles a canceled worker.
func (q *SQLQueue) Cancel(ctx context.Context, jobID string, result *api.WorkerResult) error {
	if err := q.StopExecution(ctx, jobID); err != nil {
		return err
	}
	return q.FinishCanceled(ctx, jobID, "", result)
}

// StopExecution retains the workspace until runtime has released it.
func (q *SQLQueue) StopExecution(ctx context.Context, jobID string) error {
	task, ok, err := q.reads.ReadTask(ctx, jobID)
	if err != nil {
		return err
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
	task, ok, err = q.reads.ReadTask(fenceCtx, jobID)
	if err != nil {
		return err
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
		return interruptErr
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
func (q *SQLQueue) FinishCanceled(ctx context.Context, jobID, reason string, result *api.WorkerResult) error {
	if result == nil {
		q.mu.Lock()
		deps := q.cancelReports
		q.mu.Unlock()
		var err error
		if result, err = cancellationResultForJob(ctx, q.reads, jobID, deps); err != nil {
			return err
		}
	}
	return q.finalizeCanceled(ctx, jobID, reason, result)
}

func (q *SQLQueue) finalizeCanceled(ctx context.Context, jobID, reason string, result *api.WorkerResult) error {
	// Read the workspace before the cancel clears it.
	task, ok, err := q.store.readTask(ctx, jobID)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("job not found: %s", jobID)
	}
	if task.Status.IsTerminal() {
		q.clearCancelWriteLoss(jobID)
		copyCanceledResult(task, result)
		return nil
	}
	var kept keptChanges
	save := func() error {
		inspected := false
		settlement := q.Branches.settleCanceledRuntime(ctx, jobID, func() {
			kept = q.Branches.keepChanges(ctx, task, false)
			inspected = true
		})
		q.recordCancelWriteLoss(jobID, extractWriteLossDetails(settlement.Report()))
		if settlement.Err == nil && !inspected && task.WorkspaceRoot != "" {
			inspect, kindErr := needsRoundInspection(task)
			if kindErr != nil {
				kept = holdUnreadableRound(kindErr)
				return nil
			}
			kept.held = q.Branches.keepWorkspace(ctx, task)
			if inspect {
				// Mandatory retention can run without surveying this round.
				kept.changes.Err = errors.New("worker runtime settled without inspecting the round")
			}
		}
		return settlement.Err
	}
	if task.WorkspaceRoot != "" {
		if err := workspace.WithExclusiveBranch(task.WorkspaceStateRoot, task.WorkspaceRoot, save); err != nil {
			return err
		}
	} else if err := save(); err != nil {
		return err
	}
	stopped := api.WorkerResult{Status: string(api.WorkerStatusCanceled)}
	if result != nil {
		stopped = *result
	}
	stopped.ChangeReport = kept.changes.report(stopped.ChangeReport, kept.checkpointID != "")
	if stopped.Summary == "" && stopped.ChangeReport != nil {
		stopped.Summary = cancellationSummary(*task, reason, *stopped.ChangeReport)
	}
	kept.describe(q.failureCatalog, task.WorkspaceRoot)
	kept.addRecoveryNotice(&stopped)
	addWriteLossNotice(&stopped, task, q.recordCancelWriteLoss(jobID, nil))
	var won bool
	if err := q.Branches.retryOnFullDisk(func() (err error) {
		won, err = q.store.CancelJob(ctx, jobID, &stopped, kept)
		return err
	}); err != nil {
		return err
	}
	q.clearCancelWriteLoss(jobID)
	if !won {
		current, found, err := q.store.readTask(ctx, jobID)
		if err == nil && found {
			copyCanceledResult(current, result)
		}
		return err
	}
	// Direct cancellation projects the result the caller holds. The poller reads the committed row.
	if result != nil {
		*result = stopped
	}
	if !kept.any() {
		q.Branches.destroyWorkerWorkspace(ctx, task)
	}
	q.changes.byID(ctx, jobID)
	return nil
}
