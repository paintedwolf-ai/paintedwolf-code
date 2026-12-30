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
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type ReviewAssignmentActiveError struct{ JobID string }

func (e *ReviewAssignmentActiveError) Error() string {
	return "review assignment already has active job " + e.JobID
}

// InsertTask inserts a worker job row.
func (s *SQLStore) InsertTask(ctx context.Context, task api.WorkerTask) error {
	return s.InsertTaskWithTx(ctx, task, nil)
}

// InsertTaskWithTx inserts a worker job row and optionally invokes afterInsert
// inside the same SQLite transaction before committing.
func (s *SQLStore) InsertTaskWithTx(ctx context.Context, task api.WorkerTask, afterInsert func(tx *sql.Tx) error) error {
	if task.ID == "" {
		task.ID = uuid.NewString()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	if err := insertTask(ctx, q, task, false); err != nil {
		return err
	}
	if afterInsert != nil {
		if err := afterInsert(tx); err != nil {
			return err
		}
	}
	if err := s.jobs.EnqueueJobEventTx(ctx, tx, s.outbox, task.ID); err != nil {
		return err
	}
	return tx.Commit()
}

func insertTask(ctx context.Context, queries *db.Queries, task api.WorkerTask, allowEmptyPrompt bool) error {
	if !task.EffectiveScope().Mode.Valid() {
		return workerrecords.ErrInvalidScope
	}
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
	isolatedWorkspace := int64(0)
	if task.IsolatedWorkspace {
		isolatedWorkspace = 1
	}
	workspaceRootsJSON := ""
	if len(task.WorkspaceRoots) > 0 {
		if err := jobstate.ValidateWorkspaceRoots(task.WorkspaceRoots); err != nil {
			return fmt.Errorf("worker task %s workspace roots: %w", task.ID, err)
		}
		rawRoots, err := db.MarshalJSON(task.WorkspaceRoots)
		if err != nil {
			return err
		}
		workspaceRootsJSON = rawRoots.String
	}
	err = queries.InsertWorkerJob(ctx, db.InsertWorkerJobParams{
		ID:                 task.ID,
		ProjectID:          task.ProjectID,
		WorkspaceRootID:    db.NullString(task.WorkspaceRootID),
		WorkspacePath:      task.WorkspacePath,
		WorkspaceKey:       enginepaths.ProjectKey(task.WorkspacePath),
		DelegationID:       db.NullString(task.DelegationID),
		LegID:              db.NullString(task.LegID),
		ParentSessionID:    db.NullString(task.ParentSessionID),
		SourceToolCallID:   task.SourceCall.ID,
		SourceArgsDigest:   task.SourceCall.ArgsDigest,
		ChildSessionID:     db.NullString(task.ChildSessionID),
		WorkflowRunID:      db.NullString(task.WorkflowRunID),
		WorkflowPhase:      task.WorkflowPhase,
		WorkflowWorkID:     task.WorkflowWorkID,
		ExecutionTarget:    string(task.ExecutionTarget),
		RunnerID:           db.NullString(task.RunnerID),
		ClaimedBy:          db.NullString(task.ClaimedBy),
		ClaimToken:         db.NullString(task.ClaimToken),
		Attempt:            int64(task.Attempt),
		AgentType:          task.AgentType,
		Status:             string(task.Status),
		HoldReason:         task.HoldReason,
		IsolatedWorkspace:  isolatedWorkspace,
		SpawnReason:        db.NullString(string(task.SpawnReason)),
		Prompt:             task.Prompt,
		Brief:              task.Brief,
		FilesJson:          filesJSON,
		ScopeJson:          scopeJSON,
		ResultJson:         resultJSON,
		Error:              db.NullString(task.Error),
		FailureJson:        failureJSON,
		CreatedAt:          timelayout.Format(task.CreatedAt),
		StartedAt:          db.NullTimePtr(task.StartedAt),
		CompletedAt:        db.NullTimePtr(task.CompletedAt),
		OverlayID:          db.NullString(task.OverlayID),
		ToolLoopsUsed:      workerJobCount(task.ToolLoopsUsed),
		ToolCallsUsed:      workerJobCount(task.ToolCallsUsed),
		WorkspaceRootsJson: workspaceRootsJSON,
	})
	if err != nil {
		return err
	}
	if err := queries.BindWatchWorker(ctx, task.ID, task.ParentSessionID, task.SourceCall.ID); err != nil {
		return err
	}
	for _, id := range task.AfterWorkers {
		if err := queries.InsertWorkerPrerequisite(ctx, db.InsertWorkerPrerequisiteParams{WorkerJobID: task.ID, PrerequisiteID: id}); err != nil {
			return err
		}
	}
	return nil
}

func workerJobCount(n int) sql.NullInt64 {
	if n <= 0 {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(n), Valid: true}
}
