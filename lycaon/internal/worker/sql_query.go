package worker

import (
	"context"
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

// ListPendingOutcomes returns terminal or suspended jobs whose side effects are unacknowledged.
func (s *SQLStore) ListPendingOutcomes(ctx context.Context) ([]api.WorkerTask, error) {
	ids, err := s.queries.ListPendingWorkerOutcomeIDs(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]api.WorkerTask, 0, len(ids))
	for _, id := range ids {
		task, ok, err := s.readTaskForStop(ctx, id)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("pending worker outcome %s missing", id)
		}
		out = append(out, *task)
	}
	return out, nil
}

// HasOutcomeDelivery reports whether post-terminal side effects for jobID have been acknowledged.
func (s *SQLStore) HasOutcomeDelivery(ctx context.Context, jobID string) (bool, error) {
	n, err := s.queries.HasWorkerOutcomeDelivery(ctx, jobID)
	return n != 0, err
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
		task, _, err := jobstate.ReadableTask(s.jobs.FromRow(ctx, s.db, r))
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

// readTaskForStop returns the readable part of a damaged job so stop and
// outcome-delivery paths can settle it without guessing unreadable fields.
func (s *SQLStore) readTaskForStop(ctx context.Context, id string) (*api.WorkerTask, bool, error) {
	task, ok, err := s.readTask(ctx, id)
	if err == nil {
		return task, ok, nil
	}
	readable, damaged, readErr := jobstate.ReadableTask(nil, err)
	if readErr != nil {
		return nil, false, readErr
	}
	if damaged {
		return readable, true, nil
	}
	return nil, false, nil
}

// readTaskForStop reads a task for stopping or finishing, preserving the
// distinction between an absent row and an unreadable store while unwrapping
// DamagedError into its readable identity, state, claim, and workspace.
func readTaskForStop(ctx context.Context, tasks WorkerTasks, jobID string) (*api.WorkerTask, bool, error) {
	task, ok, err := tasks.ReadTask(ctx, jobID)
	if err == nil {
		return task, ok, nil
	}
	readable, damaged, readErr := jobstate.ReadableTask(nil, err)
	if readErr != nil {
		return nil, false, readErr
	}
	if damaged {
		return readable, true, nil
	}
	return nil, false, nil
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
