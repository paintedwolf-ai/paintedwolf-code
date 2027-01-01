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

// NewTaskReads reads the jobs of database without a queue that runs them, so no
// job shows the preparation of its workspace.
func NewTaskReads(database db.Handle) *TaskReads {
	return &TaskReads{store: NewSQLStore(database)}
}

// GetLatestByChildSessionID returns the newest run for a child session.
func (r *TaskReads) GetLatestByChildSessionID(ctx context.Context, childSessionID string) (*api.WorkerTask, bool, error) {
	if r == nil || r.store == nil {
		return nil, false, errors.New("worker queue not configured")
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

// OpenResults reads the pending peers of the worker being previewed. A peer with
// a job that cannot be read is returned without a handle.
func (r *TaskReads) OpenResults(ctx context.Context, projectID, sessionID, previewJob string) ([]overlayplan.LatestResult, error) {
	tasks, err := r.ListBySession(ctx, projectID, sessionID)
	if err != nil {
		return nil, err
	}
	source := workerroster.Source{Reader: workerops.Reader{Records: workerrecords.New(r.store.db)}}
	return source.LatestResults(ctx, sessionID, tasks, previewJob)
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

// latestAcceptedReport reads the report the host accepted for a job and when;
// it is nil when there is none.
func latestAcceptedReport(ctx context.Context, q *db.Queries, jobID string) (*api.WorkerReportAcceptance, string, error) {
	row, err := q.LatestAcceptedWorkerReport(ctx, jobID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	var result api.ToolResult
	if err := db.UnmarshalJSON(row.ToolResultJson, &result); err != nil {
		return nil, "", fmt.Errorf("%w: worker %s report: %w", db.ErrDamaged, jobID, err)
	}
	acceptance := result.WorkerReport
	if result.Tool != "complete_leg" || result.Outcome != api.ToolResultOutcomeCompleted ||
		acceptance == nil || acceptance.WorkerID != jobID || acceptance.Report == nil || acceptance.Grounding == nil {
		return nil, "", fmt.Errorf("%w: incomplete report for worker %s", db.ErrDamaged, jobID)
	}
	return acceptance, row.AcceptedAt, nil
}

// failedAttemptResult reads only findings committed to this job's root worklog
// and a host-accepted report attached to this job's child tool result. Raw
// child input, command output and unaccepted model reports remain child-local.
func failedAttemptResult(ctx context.Context, q *db.Queries, jobID string) (api.WorkerResult, error) {
	result := api.WorkerResult{Status: "failed"}
	report := &api.WorkerCompletionReport{LegStatus: api.CompletionLegStatusBlocked}
	acceptance, _, err := latestAcceptedReport(ctx, q, jobID)
	if err != nil {
		return result, err
	}
	if acceptance != nil {
		report = acceptance.Report
		result.Grounding = acceptance.Grounding
		result.ReportEvaluated = true
	}
	notes, err := q.ListFailedWorkerFindingNotes(ctx, jobID)
	if err != nil {
		return result, err
	}
	var text strings.Builder
	text.WriteString("Worker coverage is incomplete.")
	if len(notes) > 0 {
		fmt.Fprintf(&text, " Retained %d committed worklog findings.", notes[0].Total)
		for _, note := range notes {
			fmt.Fprintf(&text, "\nFinding %d: %s (%s)", note.ID, note.Summary, note.Ref)
		}
	}
	if report.Brief != "" {
		text.WriteString("\n")
		text.WriteString(report.Brief)
	}
	report.Brief = text.String()
	report.LegStatus = api.CompletionLegStatusBlocked
	result.Summary = report.Brief
	result.CompletionReport = report
	return result, nil
}

// ParentGeneration returns the durable monotonic worker-state generation of a
// parent session. A parent with no recorded change has generation 0.
func (r *TaskReads) ParentGeneration(ctx context.Context, parentSessionID string) (int64, error) {
	parentSessionID = strings.TrimSpace(parentSessionID)
	if parentSessionID == "" {
		return 0, nil
	}
	return r.store.queries.GetWorkerParentGeneration(ctx, parentSessionID)
}

// ListPendingOutcomesForParent returns only this parent session's terminal or
// decision-held jobs whose outcome delivery is still pending.
func (r *TaskReads) ListPendingOutcomesForParent(ctx context.Context, projectID, parentSessionID string) ([]api.WorkerTask, error) {
	projectID = strings.TrimSpace(projectID)
	parentSessionID = strings.TrimSpace(parentSessionID)
	if projectID == "" || parentSessionID == "" {
		return nil, nil
	}
	ids, err := r.store.queries.ListPendingWorkerOutcomeIDsByParent(ctx, db.ListPendingWorkerOutcomeIDsByParentParams{
		ProjectID:       projectID,
		ParentSessionID: parentSessionID,
	})
	if err != nil {
		return nil, err
	}
	return r.hydrateJobIDs(ctx, ids)
}

// ListPendingOverlaysForParent returns only this parent session's completed
// write jobs whose isolated overlay still awaits a merge decision.
func (r *TaskReads) ListPendingOverlaysForParent(ctx context.Context, projectID, parentSessionID string) ([]api.WorkerTask, error) {
	projectID = strings.TrimSpace(projectID)
	parentSessionID = strings.TrimSpace(parentSessionID)
	if projectID == "" || parentSessionID == "" {
		return nil, nil
	}
	ids, err := r.store.queries.ListPendingWorkerOverlayIDsByParent(ctx, db.ListPendingWorkerOverlayIDsByParentParams{
		ProjectID:       projectID,
		ParentSessionID: db.NullString(parentSessionID),
	})
	if err != nil {
		return nil, err
	}
	return r.hydrateJobIDs(ctx, ids)
}

func (r *TaskReads) hydrateJobIDs(ctx context.Context, ids []string) ([]api.WorkerTask, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	out := make([]api.WorkerTask, 0, len(ids))
	for _, id := range ids {
		task, found, err := r.store.readTask(ctx, id)
		if err != nil {
			return nil, err
		}
		if found && task != nil {
			out = append(out, *task)
		}
	}
	return out, nil
}
