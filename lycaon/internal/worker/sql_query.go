package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/timelayout"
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
			if len(out) > 0 || len(unread) > 0 {
				return out, errors.Join(unread, err)
			}
			return nil, err
		}
		for _, row := range page {
			task, ok, readErr := s.pendingOutcome(ctx, row.ID)
			if readErr != nil {
				unread = append(unread, unreadOutcome{jobID: row.ID, cause: readErr})
			} else if ok {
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
	if len(unread) > 0 {
		return out, unread
	}
	return out, nil
}

// A workflow hold has no decision to deliver. Only a decoded question can
// publish an outcome while the job is still held.
func (s *SQLStore) pendingOutcome(ctx context.Context, id string) (*api.WorkerTask, bool, error) {
	task, found, err := s.readTask(ctx, id)
	if err != nil || !found {
		return nil, false, err
	}
	if task.Status == api.WorkerStatusHeld && task.Result != nil {
		status, declared := task.Result.DeclaredStatus()
		if !declared {
			return nil, false, fmt.Errorf("%w: held job %s has an unknown result status", db.ErrDamaged, id)
		}
		return task, status == api.WorkerSummaryStatusNeedsDecision, nil
	}
	return task, task.Status.IsTerminal(), nil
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
