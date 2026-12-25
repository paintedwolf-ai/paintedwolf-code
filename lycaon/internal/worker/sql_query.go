package worker

import (
	"context"
	"errors"
	"github.com/lycaon/lycaon/internal/timelayout"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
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

// JobScope selects jobs by every field that is set.
type JobScope struct {
	ProjectID, SessionID, WorkflowRunID string
	// StopRequested selects only jobs with a recorded stop.
	StopRequested bool
}

// ListReadable returns jobs to show or stop them, a damaged one with its readable part.
func (s *SQLStore) ListReadable(ctx context.Context, scope JobScope, statuses ...api.WorkerStatus) ([]api.WorkerTask, error) {
	return s.list(ctx, workerListScope{
		projectID: strings.TrimSpace(scope.ProjectID), sessionID: strings.TrimSpace(scope.SessionID), workflowRunID: strings.TrimSpace(scope.WorkflowRunID),
		cancellationRequestedOnly: scope.StopRequested, damaged: true,
	}, statuses...)
}

// ListByWorkflowRunID returns jobs bound to a workflow run.
func (s *SQLStore) ListByWorkflowRunID(ctx context.Context, runID string, statuses ...api.WorkerStatus) ([]api.WorkerTask, error) {
	return s.list(ctx, workerListScope{workflowRunID: strings.TrimSpace(runID)}, statuses...)
}

// ListByWorkspacePath returns jobs sharing one workspace bucket.
func (s *SQLStore) ListByWorkspacePath(ctx context.Context, workspacePath string, statuses ...api.WorkerStatus) ([]api.WorkerTask, error) {
	return s.list(ctx, workerListScope{workspaceKey: enginepaths.ProjectKey(workspacePath)}, statuses...)
}

// ListPendingOutcomes returns terminal or suspended jobs whose side effects are
// unacknowledged. The error names each one that could not be read; the others
// are returned with it.
func (s *SQLStore) ListPendingOutcomes(ctx context.Context) ([]api.WorkerTask, error) {
	ids, err := s.queries.ListPendingWorkerOutcomeIDs(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]api.WorkerTask, 0, len(ids))
	var unread unreadOutcomesError
	for _, id := range ids {
		task, ok, err := jobstate.Ended(s.readTask(ctx, id))
		if err != nil {
			unread = append(unread, unreadOutcome{jobID: id, cause: err})
		} else if ok {
			out = append(out, *task)
		}
	}
	if len(unread) > 0 {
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

// MarkOutcomeDelivered acknowledges all post-terminal side effects for a job.
func (s *SQLStore) MarkOutcomeDelivered(ctx context.Context, jobID string) error {
	return s.queries.MarkWorkerOutcomeDelivered(ctx, db.MarkWorkerOutcomeDeliveredParams{
		WorkerJobID: jobID,
		DeliveredAt: timelayout.Format(time.Now().UTC()),
	})
}

type workerListScope struct {
	projectID, sessionID, workflowRunID, workspaceKey string
	cancellationRequestedOnly                         bool
	// damaged lists the readable part of a job that is damaged, for showing and stopping it.
	damaged bool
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
		rows, err = s.queries.ListWorkspaceWorkerJobs(ctx, db.ListWorkspaceWorkerJobsParams{WorkspaceKey: scope.workspaceKey, StatusesJson: raw.String})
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
		if (scope.projectID != "" && r.ProjectID != scope.projectID) || (scope.workflowRunID != "" && r.WorkflowRunID.String != scope.workflowRunID) {
			continue
		}
		task, err := s.jobs.FromRow(ctx, s.db, r)
		if scope.damaged {
			task, err = jobstate.Readable(task, err)
		}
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
func (s *SQLStore) GetLatestByChildSessionID(ctx context.Context, childSessionID string) (*api.WorkerTask, bool) {
	childSessionID = strings.TrimSpace(childSessionID)
	if childSessionID == "" {
		return nil, false
	}
	row, err := s.queries.GetLatestWorkerJobByChildSession(ctx, db.NullString(childSessionID))
	if err != nil {
		return nil, false
	}
	task, err := s.jobs.FromRow(ctx, s.db, row)
	if err != nil {
		return nil, false
	}
	return task, true
}
