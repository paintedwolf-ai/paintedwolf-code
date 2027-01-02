package worker

import (
	"context"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/timelayout"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// List returns jobs for a project with optional status filter. A damaged job
// still has to be seen, so its readable part is listed, marked as unreadable.
func (s *SQLStore) List(ctx context.Context, projectID string, statuses ...api.WorkerStatus) ([]api.WorkerTask, error) {
	return s.list(ctx, workerListScope{projectID: projectID, damagedToo: true}, statuses...)
}

// ListBySession returns jobs for a project scoped to a coordinator session.
func (s *SQLStore) ListBySession(ctx context.Context, projectID, sessionID string, statuses ...api.WorkerStatus) ([]api.WorkerTask, error) {
	return s.list(ctx, workerListScope{projectID: projectID, sessionID: strings.TrimSpace(sessionID)}, statuses...)
}

// ListByWorkflowRunID returns jobs bound to a workflow run.
func (s *SQLStore) ListByWorkflowRunID(ctx context.Context, runID string, statuses ...api.WorkerStatus) ([]api.WorkerTask, error) {
	return s.list(ctx, workerListScope{workflowRunID: strings.TrimSpace(runID)}, statuses...)
}

// StopScope selects the jobs of one project, chat or workflow run that a stop or pause covers.
type StopScope struct {
	ProjectID, SessionID, WorkflowRunID string
	// Requested narrows the list to jobs whose cancellation is requested, and
	// adds those already canceled.
	Requested bool
}

// ListToStop returns the unsettled jobs of a scope. One damaged job must not
// keep the others running, so its readable part is listed too.
func (s *SQLStore) ListToStop(ctx context.Context, scope StopScope) ([]api.WorkerTask, error) {
	if scope.ProjectID == "" && scope.SessionID == "" && scope.WorkflowRunID == "" {
		return nil, errors.New("a stop needs a project, chat or workflow run")
	}
	statuses := api.WorkerStatusUnsettledValues()
	if scope.Requested {
		statuses = append(statuses, api.WorkerStatusCanceled)
	}
	return s.list(ctx, workerListScope{
		projectID: scope.ProjectID, sessionID: scope.SessionID, workflowRunID: scope.WorkflowRunID,
		cancellationRequestedOnly: scope.Requested, damagedToo: true,
	}, statuses...)
}

// ListPendingOutcomes returns terminal or suspended jobs whose side effects are unacknowledged.
func (s *SQLStore) ListPendingOutcomes(ctx context.Context) ([]api.WorkerTask, error) {
	ids, err := s.queries.ListPendingWorkerOutcomeIDs(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]api.WorkerTask, 0, len(ids))
	for _, id := range ids {
		task, ok := s.getTask(ctx, id)
		if !ok {
			return nil, fmt.Errorf("pending worker outcome %s missing", id)
		}
		out = append(out, *task)
	}
	return out, nil
}

// MarkOutcomeDelivered acknowledges all post-terminal side effects for a job.
func (s *SQLStore) MarkOutcomeDelivered(ctx context.Context, jobID string) error {
	return s.queries.MarkWorkerOutcomeDelivered(ctx, db.MarkWorkerOutcomeDeliveredParams{
		WorkerJobID: jobID,
		DeliveredAt: timelayout.Format(time.Now().UTC()),
	})
}

type workerListScope struct {
	projectID, sessionID, workflowRunID string
	cancellationRequestedOnly           bool
	damagedToo                          bool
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
		if scope.damagedToo {
			task, err = jobstate.ReadableTask(task, err)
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

// readTaskForStop reads a job that is to be stopped, a damaged one as far as it can be read.
func readTaskForStop(ctx context.Context, tasks interface {
	ReadTask(context.Context, string) (*api.WorkerTask, bool, error)
}, jobID string) (*api.WorkerTask, bool, error) {
	read, _, readErr := tasks.ReadTask(ctx, jobID)
	task, err := jobstate.ReadableTask(read, readErr)
	return task, task != nil, err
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
