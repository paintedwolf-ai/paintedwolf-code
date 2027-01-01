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
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/worker/taskbrief"
	"github.com/lycaon/lycaon/internal/workerrecords"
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
	err := q.WithTaskAdmission(ctx, task, func() error {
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
				return q.InsertTaskTx(ctx, tx, task)
			},
			Announce: func(ctx context.Context, tx *sql.Tx) error {
				return q.AnnounceTaskTx(ctx, tx, task.ID)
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
	return nil
}

// AlreadyStartedError names the job an earlier call with the same identity and
// arguments started.
type AlreadyStartedError struct{ Task api.WorkerTask }

func (e *AlreadyStartedError) Error() string {
	return "tool call already started job " + e.Task.ID
}

func (q *SQLQueue) started(ctx context.Context, task api.WorkerTask) error {
	prior, ok, err := q.idempotentTask(ctx, task)
	if err != nil {
		return err
	}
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
	return insertTask(ctx, tx, q.store.queries.WithTx(tx), task, false)
}

// AnnounceTaskTx stages the job's event in the caller's transaction, once its
// worker and round are there for the event to name.
func (q *SQLQueue) AnnounceTaskTx(ctx context.Context, tx *sql.Tx, jobID string) error {
	return q.store.emitJobTx(ctx, tx, jobID)
}

// PublishEnqueued delivers the committed event, refreshes projections and wakes
// claimers.
func (q *SQLQueue) PublishEnqueued(ctx context.Context, jobID string) {
	q.store.notify()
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
	if err := q.StopExecution(ctx, jobID); err != nil {
		return err
	}
	return q.FinishCanceled(ctx, jobID, result)
}

// StopExecution retains the workspace until runtime has released it.
func (q *SQLQueue) StopExecution(ctx context.Context, jobID string) error {
	task, ok, err := readTaskForStop(context.WithoutCancel(ctx), q.reads, jobID)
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
	requested, err := q.fence(fenceCtx, jobID, fenceJobTx)
	if err != nil {
		return &cancellationFenceError{err: err}
	}
	if !requested {
		return nil
	}
	// A pending task may have been claimed while the fence was written.
	// On a failed read still interrupt execution, then report both errors.
	task, ok, err = readTaskForStop(context.WithoutCancel(ctx), q.reads, jobID)
	if err == nil && (!ok || task.ChildSessionID == "" && !task.Status.IsStartedUnsettled()) {
		return nil
	}
	q.mu.Lock()
	onCancel := q.onRunningCancel
	q.mu.Unlock()
	if onCancel == nil {
		return err
	}
	return errors.Join(err, onCancel(ctx, jobID))
}

// RequestCancellation records a stop and fences claims and execution outcomes
// in one transaction, before anything is joined or interrupted.
func (q *SQLQueue) RequestCancellation(ctx context.Context, jobID string, stop workerrecords.Stop) (bool, error) {
	return q.fence(ctx, jobID, func(ctx context.Context, queries *db.Queries, jobID, at string) (bool, error) {
		return workerrecords.RecordStopTx(ctx, queries, jobID, stop, at)
	})
}

// A full disk can roll back a stop before another attempt sees a different
// job or claim. Only the committed transaction chooses what to cancel.
func cancellationWrite[T any](ctx context.Context, q *SQLQueue, write func(*db.Queries) (T, error)) (T, error) {
	var committed T
	err := q.Branches.retryOnFullDisk(func() error {
		var candidate T
		err := q.store.inTx(ctx, func(queries *db.Queries, _ *sql.Tx) (err error) {
			candidate, err = write(queries)
			return err
		})
		if err == nil {
			committed = candidate
		}
		return err
	})
	return committed, err
}

func (q *SQLQueue) fence(ctx context.Context, jobID string, record func(ctx context.Context, queries *db.Queries, jobID, at string) (bool, error)) (bool, error) {
	return cancellationWrite(ctx, q, func(queries *db.Queries) (bool, error) {
		return record(ctx, queries, jobID, timelayout.Format(time.Now().UTC()))
	})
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

// A late stop follows only the continuation chain admitted by settlement.
// Read the chain and record the stop in the same transaction.
func requestWorkerStopByJob(ctx context.Context, q *SQLQueue, jobID string, stop workerrecords.Stop) (string, error) {
	return cancellationWrite(ctx, q, func(queries *db.Queries) (string, error) {
		round, err := queries.GetWorkerRoundByJob(ctx, jobID)
		if db.IsNoRows(err) {
			return "", nil
		}
		if err != nil || !round.NextRound.Valid {
			return "", err
		}
		reach, err := queries.ObservedWorkerRoundReach(ctx, db.ObservedWorkerRoundReachParams{
			WorkerID: round.WorkerID,
			Observed: round.Ordinal,
		})
		if err != nil || reach.Live == 0 || reach.Reached != reach.Live {
			return "", err
		}
		unsettled, err := queries.GetUnsettledWorkerRound(ctx, round.WorkerID)
		if db.IsNoRows(err) {
			return "", nil
		}
		if err != nil || unsettled.Ordinal != reach.Live {
			return "", err
		}
		_, err = workerrecords.RecordStopTx(ctx, queries, unsettled.JobID, stop, timelayout.Format(time.Now().UTC()))
		return unsettled.JobID, err
	})
}

func (q *SQLQueue) TurnLostAgain(ctx context.Context, jobID string) (bool, error) {
	lost, err := q.store.queries.WorkerJobTurnLostAgain(ctx, jobID)
	return lost != 0, err
}

// RequestClaimCancellation preserves a stopped attempt when runtime cleanup must be retried.
func (q *SQLQueue) RequestClaimCancellation(ctx context.Context, claimed *api.WorkerTask) (bool, error) {
	if claimed == nil || claimed.ClaimToken == "" {
		return false, fmt.Errorf("claimed worker task required")
	}
	return cancellationWrite(ctx, q, func(queries *db.Queries) (bool, error) {
		job, err := queries.GetWorkerJob(ctx, claimed.ID)
		if db.IsNoRows(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if api.WorkerStatus(job.Status) != api.WorkerStatusRunning || db.StringFromNull(job.ClaimToken) != claimed.ClaimToken || job.CancelRequestedAt.Valid {
			return false, nil
		}
		return fenceJobTx(ctx, queries, claimed.ID, timelayout.Format(time.Now().UTC()))
	})
}

// FinishCanceled records cancellation after execution exits and its runtime settled.
func (q *SQLQueue) FinishCanceled(ctx context.Context, jobID string, result *api.WorkerResult) error {
	task, ok, err := readTaskForCancel(ctx, q.reads, jobID)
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
		settlement, retainedRec := q.Branches.settleCanceledRuntime(ctx, jobID, func() {
			kept = q.Branches.keepChanges(ctx, task, false)
			inspected = true
		}, func() bool {
			if kept.checkpointID != "" || kept.held {
				return false
			}
			if !inspected {
				return true
			}
			if kept.unsaved == nil {
				return false
			}
			return !q.Branches.keepWorkspace(ctx, task)
		})
		q.recordCancelWriteLoss(jobID, extractWriteLossDetails(settlement.Report()))
		if settlement.Err == nil && !inspected && task.WorkspaceRoot != "" {
			inspect, kindErr := needsRoundInspection(task)
			if kindErr != nil {
				kept = holdUnreadableRound(kindErr)
				return nil
			}
			if published := q.uninspectedRoundCheckpoint(ctx, task, &kept); !published {
				if retainedRec != nil {
					kept.recoveryFolder = retainedRec.QuarantineDir
					if inspect {
						// Mandatory retention ran without surveying this round.
						kept.changes.Err = errors.New("worker runtime settled without inspecting the round")
					}
				} else if saved := q.Branches.workerFiles(task); saved.Place == workspace.FilesRecovered {
					kept.recoveryFolder = saved.Folder
					kept.changes.Paths = saved.Paths
					kept.changes.observed = true
				} else {
					kept.held = q.Branches.keepWorkspace(ctx, task)
					if inspect {
						// Mandatory retention can run without surveying this round.
						kept.changes.Err = errors.New("worker runtime settled without inspecting the round")
					}
				}
			}
		}
		if settlement.Err != nil {
			return settlement.Err
		}
		return q.Branches.retainUnpublishedEnd(ctx, task, &kept, retainedRec, true)
	}
	if task.WorkspaceRoot != "" {
		if err := workspace.WithExclusiveBranch(task.WorkspaceStateRoot, task.WorkspaceRoot, save); err != nil {
			return err
		}
	} else if err := save(); err != nil {
		return err
	}
	stop, err := workerrecords.ReadJobStop(ctx, q.store.queries, jobID)
	if err != nil {
		return err
	}
	reason := ""
	if stop != nil {
		reason = stop.Reason
	}
	q.mu.Lock()
	deps := q.cancelReports
	q.mu.Unlock()
	stopped := api.WorkerResult{Status: string(api.WorkerStatusCanceled)}
	if result != nil {
		stopped = *result
	} else {
		stopped = hostCancellationResult(ctx, *task, reason, deps)
	}
	stopped.ChangeReport = kept.applyStorageLocations(kept.changes.report(stopped.ChangeReport, kept.checkpointID != ""))
	if stopped.Summary == "" && stopped.ChangeReport != nil {
		stopped.Summary = cancellationSummary(*task, reason, *stopped.ChangeReport)
	}
	kept.describe(q.store.failureCatalog, q.Branches.workerFiles(task))
	kept.addRecoveryNotice(&stopped)
	addWriteLossNotice(&stopped, task, "was canceled", q.recordCancelWriteLoss(jobID, nil))
	var won bool
	var next settlementOutcome
	if err := q.Branches.retryOnFullDisk(func() (err error) {
		won, next, err = q.store.cancelJob(ctx, task.ID, &stopped, kept)
		return err
	}); err != nil {
		return err
	}
	q.clearCancelWriteLoss(jobID)
	if !won {
		current, found, err := readTaskForCancel(ctx, q.reads, jobID)
		if err == nil && found {
			copyCanceledResult(current, result)
		}
		return err
	}
	// Direct cancellation projects the result the caller holds. The poller reads the committed row.
	stopped.NextRound, stopped.NextRefused = int(next.nextRound), next.nextRefused
	if result != nil {
		*result = stopped
	}
	if !kept.any() {
		q.Branches.destroyWorkerWorkspace(ctx, task)
	}
	q.changes.byID(ctx, task.ID)
	if next.nextJobID != "" {
		q.changes.byID(ctx, next.nextJobID)
	}
	q.outcomes.raise()
	return nil
}

// uninspectedRoundCheckpoint adopts a folder's latest checkpoint only when this
// round published it (it differs from the round's recorded start). Paths are
// the difference from that start, and a checkpoint read failure is reported in
// kept.changes.Err rather than as an empty change list.
func (q *SQLQueue) uninspectedRoundCheckpoint(ctx context.Context, task *api.WorkerTask, kept *keptChanges) bool {
	_, cpID, ok := workspace.BranchCheckpoint(task.WorkspaceRoot)
	if !ok || cpID == "" {
		return false
	}
	round, found, err := workerrecords.New(q.store.db).RoundByJob(ctx, task.ID)
	if err != nil {
		kept.changes.Err = err
		return true
	}
	startID := ""
	if found {
		var startErr error
		startID, startErr = round.LiveStart()
		if startErr != nil {
			// Start is unknown; cannot prove this round published cpID.
			return false
		}
		startID = strings.TrimSpace(startID)
	}
	if cpID == startID {
		return false
	}
	kept.checkpointID = cpID
	store, manifest, present, openErr := session.OpenTaskCheckpointStore(ctx, task, cpID)
	if openErr != nil {
		kept.changes.Err = openErr
		return true
	}
	if !present {
		kept.changes.Err = fmt.Errorf("missing checkpoint %s", cpID)
		return true
	}
	if startID != "" {
		startManifest, startErr := store.LoadManifest(startID)
		if startErr != nil {
			kept.changes.Err = startErr
			return true
		}
		delta, diffErr := startManifest.Differences(manifestChangeEntries(manifest.Entries))
		if diffErr != nil {
			kept.changes.Err = diffErr
			return true
		}
		for _, ch := range delta {
			if ch.Path.Rel != "" {
				kept.changes.Paths = append(kept.changes.Paths, ch.Path.Rel)
			}
		}
		kept.changes.observed = true
		return true
	}
	for _, entry := range manifest.Entries {
		if entry.Path.Rel != "" {
			kept.changes.Paths = append(kept.changes.Paths, entry.Path.Rel)
		}
	}
	kept.changes.observed = true
	return true
}

func manifestChangeEntries(entries []checkpoint.ManifestEntry) []layeredfs.ChangeEntry {
	out := make([]layeredfs.ChangeEntry, len(entries))
	for i, e := range entries {
		out[i] = layeredfs.ChangeEntry{
			Path:              e.Path,
			Kind:              e.Kind,
			Deleted:           e.Deleted,
			DirectoryReplaced: e.DirectoryReplaced,
			ContentChanged:    e.ContentChanged,
			MetadataChanged:   e.MetadataChanged,
			Final:             e.Final,
			Base:              e.Base,
		}
	}
	return out
}
