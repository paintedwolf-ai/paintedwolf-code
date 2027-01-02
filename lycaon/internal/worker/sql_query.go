package worker

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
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
			// The unread jobs explain only themselves, not the pages that follow.
			return out, errors.Join(append(unread.Unwrap(), err)...)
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

// readTaskForStop reads a task for stopping or finishing as a StoppableTask
// without a scope, preserving the distinction between an absent row and an
// unreadable store while unwrapping DamagedError into its readable identity,
// state, claim, and workspace.
func readTaskForStop(ctx context.Context, tasks WorkerTasks, jobID string) (*jobstate.StoppableTask, bool, error) {
	task, ok, err := readTaskForCancel(ctx, tasks, jobID)
	return jobstate.StoppableFromTask(task), ok, err
}

type workerListScope struct {
	projectID, sessionID, workflowRunID, workspaceKey string
	cancellationRequestedOnly                         bool
}

func (scope workerListScope) rows(ctx context.Context, q *db.Queries, statuses []api.WorkerStatus) ([]db.WorkerJobs, error) {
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
		return q.ListSessionWorkerJobs(ctx, db.ListSessionWorkerJobsParams{ParentSessionID: db.NullString(scope.sessionID), StatusesJson: raw.String})
	case scope.workflowRunID != "":
		return q.ListWorkflowWorkerJobs(ctx, db.ListWorkflowWorkerJobsParams{WorkflowRunID: db.NullString(scope.workflowRunID), StatusesJson: raw.String})
	case scope.projectID != "":
		return q.ListProjectWorkerJobs(ctx, db.ListProjectWorkerJobsParams{ProjectID: scope.projectID, StatusesJson: raw.String})
	default:
		return q.ListWorkerJobs(ctx, raw.String)
	}
}

func (s *SQLStore) list(ctx context.Context, scope workerListScope, statuses ...api.WorkerStatus) ([]api.WorkerTask, error) {
	rows, err := scope.rows(ctx, s.queries, statuses)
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
		task, err := s.listed(ctx, r)
		if err != nil {
			return nil, err
		}
		out = append(out, *task)
	}
	return out, nil
}

// listed reads a job for a list. A damaged job still has to be seen and stopped,
// so its readable part stays in the list, marked as unreadable.
func (s *SQLStore) listed(ctx context.Context, r db.WorkerJobs) (*api.WorkerTask, error) {
	read, readErr := s.jobs.FromRow(ctx, s.db, r)
	task, damaged, err := jobstate.ReadableTask(read, readErr)
	if err != nil {
		return nil, err
	}
	if damaged {
		s.damaged.LeaveOut(ctx, r.ID, "a worker job cannot be read in full and is listed as unreadable until it is repaired", "job_id", r.ID, "error", readErr)
	} else {
		s.damaged.Read(r.ID)
	}
	return task, nil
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
