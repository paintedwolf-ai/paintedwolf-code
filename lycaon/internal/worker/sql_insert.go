package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type ReviewAssignmentActiveError struct{ JobID string }

func (e *ReviewAssignmentActiveError) Error() string {
	return "review assignment already has active job " + e.JobID
}

// InsertTask adds a worker job and captures its reader start watermark, and runs
// record before it, in one transaction.
func (s *SQLStore) InsertTask(ctx context.Context, task api.WorkerTask, record ...func(tx *sql.Tx) error) error {
	if task.ID == "" {
		task.ID = uuid.NewString()
	}
	return s.inTx(ctx, func(q *db.Queries, tx *sql.Tx) error {
		for _, write := range record {
			if err := write(tx); err != nil {
				return err
			}
		}
		if err := insertTask(ctx, tx, q, task, false); err != nil {
			return err
		}
		return s.emitJobTx(ctx, tx, task.ID)
	})
}

// insertTask stores a job with its prerequisites and records where the event
// ledger stood when it started.
func insertTask(ctx context.Context, tx *sql.Tx, queries *db.Queries, task api.WorkerTask, allowEmptyPrompt bool) error {
	if task.ID == "" {
		task.ID = uuid.NewString()
	}
	if task.WorkflowRunID != "" {
		if err := runstate.RequireOpenRun(ctx, queries, task.WorkflowRunID); err != nil {
			return err
		}
		active, err := queries.ActiveWorkflowReviewAssignmentJob(ctx, task.ID)
		if err == nil {
			return &ReviewAssignmentActiveError{JobID: active}
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if err := normalizeWorkerInstructions(&task, allowEmptyPrompt); err != nil {
		return err
	}
	if task.CreatedAt.IsZero() {
		task.CreatedAt = time.Now().UTC()
	}
	switch task.Status {
	case api.WorkerStatusPending, api.WorkerStatusRunning, api.WorkerStatusWaiting,
		api.WorkerStatusHeld, api.WorkerStatusComplete, api.WorkerStatusFailed,
		api.WorkerStatusCanceled:
	case "":
		task.Status = api.WorkerStatusPending
	default:
		return fmt.Errorf("worker task: unknown status %q", task.Status)
	}
	filesJSON, err := db.MarshalJSON(task.Files)
	if err != nil {
		return err
	}
	resultJSON, err := db.MarshalJSON(task.Result)
	if err != nil {
		return err
	}
	failureJSON, err := db.MarshalJSON(task.Failure)
	if err != nil {
		return err
	}
	scopeJSON, err := db.MarshalJSON(task.Scope)
	if err != nil {
		return err
	}
	err = queries.InsertWorkerJob(ctx, db.InsertWorkerJobParams{
		ID:               task.ID,
		ProjectID:        task.ProjectID,
		WorkspaceRootID:  db.NullString(task.WorkspaceRootID),
		WorkspacePath:    task.WorkspacePath,
		WorkspaceKey:     enginepaths.ProjectKey(task.WorkspacePath),
		DelegationID:     db.NullString(task.DelegationID),
		LegID:            db.NullString(task.LegID),
		ParentSessionID:  db.NullString(task.ParentSessionID),
		SourceToolCallID: task.SourceToolCallID,
		SourceArgsDigest: task.SourceArgsDigest,
		ChildSessionID:   db.NullString(task.ChildSessionID),
		WorkflowRunID:    db.NullString(task.WorkflowRunID),
		WorkflowPhase:    task.WorkflowPhase,
		WorkflowWorkID:   task.WorkflowWorkID,
		ExecutionTarget:  string(task.ExecutionTarget),
		RunnerID:         db.NullString(task.RunnerID),
		ClaimedBy:        db.NullString(task.ClaimedBy),
		ClaimToken:       db.NullString(task.ClaimToken),
		Attempt:          int64(task.Attempt),
		HeartbeatAt:      db.NullTimePtr(task.HeartbeatAt),
		LeaseExpiresAt:   db.NullTimePtr(task.LeaseExpiresAt),
		AgentType:        task.AgentType,
		Status:           string(task.Status),
		SpawnReason:      db.NullString(string(task.SpawnReason)),
		Prompt:           task.Prompt,
		Brief:            task.Brief,
		FilesJson:        filesJSON,
		ScopeJson:        scopeJSON,
		ResultJson:       resultJSON,
		Error:            db.NullString(task.Error),
		FailureJson:      failureJSON,
		CreatedAt:        timelayout.Format(task.CreatedAt),
		StartedAt:        db.NullTimePtr(task.StartedAt),
		CompletedAt:      db.NullTimePtr(task.CompletedAt),
		OverlayID:        db.NullString(task.OverlayID),
		ToolLoopsUsed:    workerJobCount(task.ToolLoopsUsed),
		ToolCallsUsed:    workerJobCount(task.ToolCallsUsed),
	})
	if err != nil {
		return err
	}
	if err := queries.BindWatchWorker(ctx, task.ID, task.ParentSessionID, task.SourceToolCallID); err != nil {
		return err
	}
	for _, id := range task.AfterWorkers {
		if err := queries.InsertWorkerPrerequisite(ctx, db.InsertWorkerPrerequisiteParams{WorkerJobID: task.ID, PrerequisiteID: id}); err != nil {
			return err
		}
	}
	return questionledgers.RecordTaskStartedTx(ctx, tx, "worker", task.ID)
}

func workerJobCount(n int) sql.NullInt64 {
	if n <= 0 {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(n), Valid: true}
}
