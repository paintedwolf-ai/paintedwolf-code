package worker

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// TaskReads answers persisted worker task reads: lookups, listings and the
// durable identity projections admission checks. It never changes a task;
// settlement and its delivery marks stay with SQLQueue.
type TaskReads struct {
	// ParentReads serves the bounded reads scoped to one parent session.
	ParentReads *ParentReadStore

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

// ListPendingOverlayPromote returns completed write workers awaiting overlay
// promote. Shelved changes stay unlanded on purpose and are not listed.
func (r *TaskReads) ListPendingOverlayPromote(ctx context.Context, sessionID string) ([]api.WorkerTask, error) {
	tasks, err := r.ListBySession(ctx, "", sessionID, api.WorkerStatusComplete)
	if err != nil {
		return nil, err
	}
	shelvedIDs, err := r.store.queries.ListShelvedWorkerJobs(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	shelved := make(map[string]struct{}, len(shelvedIDs))
	for _, id := range shelvedIDs {
		shelved[id] = struct{}{}
	}
	var pending []api.WorkerTask
	for _, task := range tasks {
		if !task.EffectiveScope().IsWrite() || strings.TrimSpace(task.WorkspaceRoot) == "" {
			continue
		}
		if task.MergeStatus != api.WorkerMergeStatusPending {
			continue
		}
		if _, ok := shelved[task.ID]; ok {
			continue
		}
		pending = append(pending, task)
	}
	return pending, nil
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
	return r.store.readTask(ctx, jobID)
}

// ReadPendingOutcome loads the job's current unacknowledged outcome. Only a
// job with no pending outcome returns false with no error; a failed read
// returns its error.
func (r *TaskReads) ReadPendingOutcome(ctx context.Context, jobID string) (*api.WorkerTask, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, sqlQueueGetTimeout)
	defer cancel()
	return r.store.readPendingOutcome(ctx, jobID)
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
