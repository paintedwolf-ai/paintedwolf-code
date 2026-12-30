package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// List returns jobs for a project with optional status filter.
func (s *SQLStore) List(ctx context.Context, projectID string, statuses ...api.WorkerStatus) ([]api.WorkerTask, error) {
	return s.list(ctx, workerListScope{projectID: projectID}, statuses...)
}

// ListBySession returns jobs for a project scoped to a coordinator session.
func (s *SQLStore) ListBySession(ctx context.Context, projectID, sessionID string, statuses ...api.WorkerStatus) ([]api.WorkerTask, error) {
	return s.list(ctx, workerListScope{projectID: projectID, sessionID: strings.TrimSpace(sessionID)}, statuses...)
}

// ListByWorkflowRunID returns jobs bound to a workflow run.
func (s *SQLStore) ListByWorkflowRunID(ctx context.Context, runID string, statuses ...api.WorkerStatus) ([]api.WorkerTask, error) {
	return s.list(ctx, workerListScope{workflowRunID: strings.TrimSpace(runID)}, statuses...)
}

func (s *SQLStore) ListCancellationRequestsByRunID(ctx context.Context, runID string) ([]api.WorkerTask, error) {
	return s.list(ctx, workerListScope{workflowRunID: strings.TrimSpace(runID), cancellationRequestedOnly: true},
		api.WorkerStatusPending, api.WorkerStatusRunning, api.WorkerStatusWaiting, api.WorkerStatusHeld, api.WorkerStatusCanceled)
}

// ListByWorkspacePath returns jobs sharing one workspace bucket.
func (s *SQLStore) ListByWorkspacePath(ctx context.Context, workspacePath string, statuses ...api.WorkerStatus) ([]api.WorkerTask, error) {
	return s.list(ctx, workerListScope{workspaceKey: enginepaths.ProjectKey(workspacePath)}, statuses...)
}

const defaultPendingOutcomePageLimit = 256

// ListPendingOutcomes returns terminal or suspended jobs whose side effects are
// unacknowledged. It paginates through all pages so unreadable jobs at the front
// never hide later ones; the next pass begins at the front again so repaired
// jobs are picked up. The error names each job that could not be read; the
// others are returned with it.
func (s *SQLStore) ListPendingOutcomes(ctx context.Context) ([]api.WorkerTask, error) {
	limit := s.outcomePageLimit
	if limit <= 0 {
		limit = defaultPendingOutcomePageLimit
	}
	var (
		out      []api.WorkerTask
		unread   unreadOutcomesError
		afterID  string
		afterCmp string
		afterCrt string
	)
	for {
		page, err := s.queries.ListPendingWorkerOutcomeIDs(ctx, db.ListPendingWorkerOutcomeIDsParams{
			AfterID:          afterID,
			AfterCompletedAt: afterCmp,
			AfterCreatedAt:   afterCrt,
			PageLimit:        int64(limit),
		})
		if err != nil {
			return out, errors.Join(unread, err)
		}
		for _, row := range page {
			task, found, err := s.readTask(ctx, row.ID)
			if err != nil {
				unread = append(unread, unreadOutcome{jobID: row.ID, cause: err})
			} else if found {
				out = append(out, *task)
			}
		}
		if len(page) < limit {
			break
		}
		last := page[len(page)-1]
		afterID = last.ID
		afterCmp = last.CompletedAtKey
		afterCrt = last.CreatedAt
	}
	if len(unread) != 0 {
		return out, unread
	}
	return out, nil
}

// HasOutcomeDelivery reports whether post-terminal side effects for jobID have been acknowledged.
func (s *SQLStore) HasOutcomeDelivery(ctx context.Context, jobID string) (bool, error) {
	n, err := s.queries.HasWorkerOutcomeDelivery(ctx, jobID)
	return n != 0, err
}

// unreadOutcomesError names the jobs whose outcome is pending and could not be read.
type unreadOutcomesError []unreadOutcome

type unreadOutcome struct {
	jobID string
	cause error
}

func (o unreadOutcome) Error() string {
	return "pending worker outcome " + o.jobID + " could not be read: " + o.cause.Error()
}

func (o unreadOutcome) Unwrap() error { return o.cause }

func (e unreadOutcomesError) Error() string { return errors.Join(e.Unwrap()...).Error() }

func (e unreadOutcomesError) Unwrap() []error {
	causes := make([]error, 0, len(e))
	for _, outcome := range e {
		causes = append(causes, outcome)
	}
	return causes
}

// OutcomeKind distinguishes a terminal worker result from a pending decision.
type OutcomeKind string

const (
	OutcomeKindResult   OutcomeKind = "result"
	OutcomeKindDecision OutcomeKind = "decision"
)

// PendingOutcome identifies one specific undelivered outcome of a worker job.
type PendingOutcome struct {
	Task api.WorkerTask
	Kind OutcomeKind
	ID   string
}

// GetPendingOutcome reads the job's current undelivered outcome row and task.
func (s *SQLStore) GetPendingOutcome(ctx context.Context, jobID string) (PendingOutcome, bool, error) {
	row, err := s.queries.GetPendingWorkerOutcome(ctx, jobID)
	if db.IsNoRows(err) {
		return PendingOutcome{}, false, nil
	}
	if err != nil {
		return PendingOutcome{}, false, err
	}
	if !row.OutcomeID.Valid || strings.TrimSpace(row.OutcomeID.String) == "" {
		return PendingOutcome{}, false, fmt.Errorf("%w: worker job %s missing %s outcome row", db.ErrDamaged, jobID, row.OutcomeKind)
	}
	task, ok, err := s.readTask(ctx, jobID)
	if err != nil || !ok {
		return PendingOutcome{}, false, err
	}
	return PendingOutcome{
		Task: *task,
		Kind: OutcomeKind(row.OutcomeKind),
		ID:   row.OutcomeID.String,
	}, true, nil
}

// MarkOutcomeDelivered acknowledges the current terminal result for a job.
func (s *SQLStore) MarkOutcomeDelivered(ctx context.Context, jobID string) error {
	_, err := s.queries.MarkWorkerCurrentOutcomeDelivered(ctx, db.MarkWorkerCurrentOutcomeDeliveredParams{
		WorkerJobID: jobID,
		DeliveredAt: sql.NullString{String: timelayout.Format(time.Now().UTC()), Valid: true},
	})
	return err
}

// MarkOutcomeDeliveredFor acknowledges one specific outcome row if it is still
// the undelivered outcome for jobID. Zero rows affected returns (false, nil).
func (s *SQLStore) MarkOutcomeDeliveredFor(ctx context.Context, jobID string, kind OutcomeKind, outcomeID string) (bool, error) {
	now := sql.NullString{String: timelayout.Format(time.Now().UTC()), Valid: true}
	switch kind {
	case OutcomeKindResult:
		n, err := s.queries.MarkWorkerResultDelivered(ctx, db.MarkWorkerResultDeliveredParams{
			WorkerJobID: jobID,
			OutcomeID:   outcomeID,
			DeliveredAt: now,
		})
		return n > 0, err
	case OutcomeKindDecision:
		n, err := s.queries.MarkWorkerDecisionDelivered(ctx, db.MarkWorkerDecisionDeliveredParams{
			WorkerJobID: jobID,
			OutcomeID:   outcomeID,
			DeliveredAt: now,
		})
		return n > 0, err
	default:
		return false, fmt.Errorf("mark outcome delivered for %s: unknown outcome kind %q", jobID, kind)
	}
}

// readTaskForStop reads a task for stopping or finishing as a StoppableTask
// without a scope, preserving the distinction between an absent row and an
// unreadable store while unwrapping DamagedError into its readable identity,
// state, claim, and workspace.
func readTaskForStop(ctx context.Context, tasks WorkerTasks, jobID string) (*jobstate.StoppableTask, bool, error) {
	task, ok, err := tasks.ReadTask(ctx, jobID)
	if err == nil {
		if !ok {
			return nil, false, nil
		}
		return jobstate.StoppableFromTask(task), true, nil
	}
	readable, damaged, readErr := jobstate.ReadableForStop(nil, err)
	if readErr != nil {
		return nil, false, readErr
	}
	if damaged {
		return readable, true, nil
	}
	return nil, false, nil
}

type workerListScope struct {
	projectID, sessionID, workflowRunID, workspaceKey string
	cancellationRequestedOnly                         bool
}

func (s *SQLStore) list(ctx context.Context, scope workerListScope, statuses ...api.WorkerStatus) ([]api.WorkerTask, error) {
	var rows []db.WorkerJobs
	var err error
	filter := make([]string, 0, len(statuses))
	for _, status := range statuses {
		filter = append(filter, string(status))
	}
	raw, err := db.MarshalJSON(filter)
	if err != nil {
		return nil, err
	}
	switch {
	case scope.sessionID != "":
		rows, err = s.queries.ListSessionWorkerJobs(ctx, db.ListSessionWorkerJobsParams{ParentSessionID: db.NullString(scope.sessionID), StatusesJson: raw.String})
	case scope.workflowRunID != "":
		rows, err = s.queries.ListWorkflowWorkerJobs(ctx, db.ListWorkflowWorkerJobsParams{WorkflowRunID: db.NullString(scope.workflowRunID), StatusesJson: raw.String})
	case scope.workspaceKey != "":
		rows, err = s.queries.ListWorkerJobs(ctx, raw.String)
	case scope.projectID != "":
		rows, err = s.queries.ListProjectWorkerJobs(ctx, db.ListProjectWorkerJobsParams{ProjectID: scope.projectID, StatusesJson: raw.String})
	default:
		rows, err = s.queries.ListWorkerJobs(ctx, raw.String)
	}
	if err != nil {
		return nil, err
	}
	out := make([]api.WorkerTask, 0, len(rows))
	for _, r := range rows {
		if scope.cancellationRequestedOnly && !r.CancelRequestedAt.Valid {
			continue
		}
		if (scope.projectID != "" && r.ProjectID != scope.projectID) || (scope.workflowRunID != "" && r.WorkflowRunID.String != scope.workflowRunID) || (scope.workspaceKey != "" && r.WorkspaceKey != scope.workspaceKey) {
			continue
		}
		task, err := s.jobs.FromRow(ctx, s.db, r)
		if err != nil {
			return nil, err
		}
		out = append(out, *task)
	}
	return out, nil
}

func (s *SQLStore) getTask(ctx context.Context, id string) (*api.WorkerTask, bool) {
	task, found, _ := s.readTask(ctx, id)
	return task, found
}

func (s *SQLStore) readTask(ctx context.Context, id string) (*api.WorkerTask, bool, error) {
	row, err := s.queries.GetWorkerJob(ctx, id)
	return s.taskFromLookup(ctx, row, err)
}

func (s *SQLStore) taskFromLookup(ctx context.Context, row db.WorkerJobs, err error) (*api.WorkerTask, bool, error) {
	if db.IsNoRows(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	task, err := s.jobs.FromRow(ctx, s.db, row)
	if err != nil {
		return nil, false, err
	}
	return task, true, nil
}

// GetLatestByChildSessionID returns the newest run for a child session.
func (s *SQLStore) GetLatestByChildSessionID(ctx context.Context, childSessionID string) (*api.WorkerTask, bool, error) {
	childSessionID = strings.TrimSpace(childSessionID)
	if childSessionID == "" {
		return nil, false, errors.New("worker child session required")
	}
	row, err := s.queries.GetLatestWorkerJobByChildSession(ctx, db.NullString(childSessionID))
	return s.taskFromLookup(ctx, row, err)
}
