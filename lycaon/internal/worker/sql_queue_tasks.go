package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/pkg/api"
)

// TaskReads answers persisted worker task reads: lookups, listings and the
// durable identity projections admission checks. It never changes a task;
// settlement and its delivery marks stay with SQLQueue.
type TaskReads struct {
	store    *SQLStore
	branches *BranchService
}

// GetLatestByChildSessionID returns the newest run for a child session.
func (r *TaskReads) GetLatestByChildSessionID(ctx context.Context, childSessionID string) (*api.WorkerTask, bool) {
	if r == nil || r.store == nil {
		return nil, false
	}
	return r.store.GetLatestByChildSessionID(ctx, childSessionID)
}

// List returns tasks for a project.
func (r *TaskReads) List(ctx context.Context, projectID string, status ...api.WorkerStatus) ([]api.WorkerTask, error) {
	tasks, err := r.store.List(ctx, projectID, status...)
	r.branches.decorateWorkspacePreparations(tasks)
	return tasks, err
}

func (r *TaskReads) ListPendingOutcomes(ctx context.Context) ([]api.WorkerTask, error) {
	return r.store.ListPendingOutcomes(ctx)
}

func (r *TaskReads) GetPendingOutcome(ctx context.Context, jobID string) (PendingOutcome, bool, error) {
	// The outcome identity and the projected task must describe the same instant.
	var pending PendingOutcome
	err := db.InReadSnapshot(ctx, r.store.db, func(tx *sql.Tx) error {
		q := r.store.queries.WithTx(tx)
		row, err := q.GetPendingWorkerOutcome(ctx, jobID)
		if db.IsNoRows(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if !row.OutcomeID.Valid || strings.TrimSpace(row.OutcomeID.String) == "" {
			return fmt.Errorf("%w: worker job %s missing %s outcome row", db.ErrDamaged, jobID, row.OutcomeKind)
		}
		job, err := q.GetWorkerJob(ctx, jobID)
		if err != nil {
			return err
		}
		task, err := r.store.jobs.FromRow(ctx, tx, job)
		if err != nil {
			return err
		}
		pending = PendingOutcome{Task: *task, Kind: OutcomeKind(row.OutcomeKind), ID: row.OutcomeID.String}
		return nil
	})
	return pending, err == nil && pending.ID != "", err
}

// ListBySession returns tasks for a project scoped to a coordinator session.
func (r *TaskReads) ListBySession(ctx context.Context, projectID, sessionID string, status ...api.WorkerStatus) ([]api.WorkerTask, error) {
	tasks, err := r.store.ListBySession(ctx, projectID, sessionID, status...)
	r.branches.decorateWorkspacePreparations(tasks)
	return tasks, err
}

// ListByWorkflowRunID returns tasks bound to a workflow run.
func (r *TaskReads) ListByWorkflowRunID(ctx context.Context, runID string, status ...api.WorkerStatus) ([]api.WorkerTask, error) {
	return r.store.ListByWorkflowRunID(ctx, runID, status...)
}

func (r *TaskReads) ListCancellationRequestsByRunID(ctx context.Context, runID string) ([]api.WorkerTask, error) {
	return r.store.ListCancellationRequestsByRunID(ctx, runID)
}

// OpenResults reads the pending peers of the worker being previewed.
func (r *TaskReads) OpenResults(ctx context.Context, projectID, sessionID, previewJob string) ([]overlayplan.LatestResult, error) {
	tasks, err := r.ListBySession(ctx, projectID, sessionID)
	if err != nil {
		return nil, err
	}
	source := workerroster.Source{Reader: workerops.Reader{Records: workerrecords.New(r.store.db)}}
	return source.LatestResults(ctx, sessionID, tasks, previewJob)
}

// ListLiveOverlaysForSession returns actionable write overlays.
func (r *TaskReads) ListLiveOverlaysForSession(ctx context.Context, sessionID string) ([]api.WorkerTask, error) {
	tasks, err := r.ListBySession(ctx, "", sessionID,
		api.WorkerStatusPending, api.WorkerStatusRunning, api.WorkerStatusWaiting, api.WorkerStatusComplete, api.WorkerStatusHeld)
	if err != nil {
		return nil, err
	}
	return filterLiveOverlays(tasks), nil
}

// Get returns a task within a bounded lookup for callers without a context.
func (r *TaskReads) Get(jobID string) (*api.WorkerTask, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), sqlQueueGetTimeout)
	defer cancel()
	return r.Lookup(ctx, jobID)
}

// ReadTask loads the persisted task for a decision that lasts. Only an absent
// job row returns false with no error; Get reports a failed read the same way.
func (r *TaskReads) ReadTask(ctx context.Context, jobID string) (*api.WorkerTask, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, sqlQueueGetTimeout)
	defer cancel()
	task, ok, err := r.store.readTask(ctx, jobID)
	if err == nil && ok && task != nil && r.branches != nil {
		r.branches.decorateTask(task)
	}
	return task, ok, err
}

func (r *TaskReads) AttemptsSpent(ctx context.Context, jobID string) (int, bool, error) {
	report, acceptedAt, err := latestAcceptedReport(ctx, r.store.queries, jobID)
	if err != nil {
		return 0, false, err
	}
	spent, err := r.store.queries.CountWorkerAttemptsAfter(ctx, db.CountWorkerAttemptsAfterParams{WorkerJobID: jobID, After: acceptedAt})
	return int(spent), report != nil, err
}

// Lookup returns a task under the caller's context.
func (r *TaskReads) Lookup(ctx context.Context, jobID string) (*api.WorkerTask, bool) {
	task, ok := r.store.getTask(ctx, jobID)
	if ok && task != nil {
		r.branches.decorateTask(task)
	}
	return task, ok
}

// LookupByResult resolves a settled round's result handle to the job that produced it.
func (r *TaskReads) LookupByResult(ctx context.Context, resultHandle string) (*api.WorkerTask, bool) {
	if r == nil || r.store == nil {
		return nil, false
	}
	owner, err := r.store.queries.GetWorkerResultOwner(ctx, strings.TrimSpace(resultHandle))
	if err != nil {
		return nil, false
	}
	return r.Lookup(ctx, owner.WorkerJobID)
}

// TaskReceipt resolves a durable native-tool receipt before mutable spawn checks.
func (r *TaskReads) TaskReceipt(ctx context.Context, sessionID, callID string) (*api.WorkerTask, error) {
	row, err := r.store.queries.GetWorkerJobBySourceToolCall(ctx, db.GetWorkerJobBySourceToolCallParams{
		ParentSessionID: db.NullString(sessionID), SourceToolCallID: callID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return r.store.jobs.FromRow(ctx, r.store.db, row)
}

func filterLiveOverlays(tasks []api.WorkerTask) []api.WorkerTask {
	out := make([]api.WorkerTask, 0, len(tasks))
	for _, task := range tasks {
		if !task.EffectiveScope().IsWrite() {
			continue
		}
		if strings.TrimSpace(task.WorkspaceRoot) == "" && task.Status == api.WorkerStatusComplete {
			continue
		}
		if task.MergeStatus != "" && !task.MergeStatus.IsInFlight() {
			continue
		}
		out = append(out, task)
	}
	return out
}
