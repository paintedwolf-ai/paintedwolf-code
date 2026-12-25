package jobstate

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/workeridentity"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// FromRow maps a generated worker_jobs row onto the wire type.
func (reader Reader) FromRow(ctx context.Context, database db.DBTX, r db.WorkerJobs) (*api.WorkerTask, error) {
	task := api.WorkerTask{
		ID:               r.ID,
		ProjectID:        r.ProjectID,
		WorkspacePath:    r.WorkspacePath,
		ExecutionTarget:  api.ExecutionTarget(r.ExecutionTarget),
		AgentType:        r.AgentType,
		Status:           api.WorkerStatus(r.Status),
		WorkspaceRootID:  db.StringFromNull(r.WorkspaceRootID),
		OverlayID:        db.StringFromNull(r.OverlayID),
		DelegationID:     db.StringFromNull(r.DelegationID),
		LegID:            db.StringFromNull(r.LegID),
		ParentSessionID:  db.StringFromNull(r.ParentSessionID),
		SourceToolCallID: r.SourceToolCallID,
		SourceArgsDigest: r.SourceArgsDigest,
		ChildSessionID:   db.StringFromNull(r.ChildSessionID),
		WorkflowRunID:    db.StringFromNull(r.WorkflowRunID),
		WorkflowPhase:    r.WorkflowPhase,
		WorkflowWorkID:   r.WorkflowWorkID,
		RunnerID:         db.StringFromNull(r.RunnerID),
		ClaimedBy:        db.StringFromNull(r.ClaimedBy),
		ClaimToken:       db.StringFromNull(r.ClaimToken),
		Attempt:          int(r.Attempt),
		Prompt:           r.Prompt,
		Brief:            r.Brief,
		Error:            db.StringFromNull(r.Error),
	}
	if r.SpawnReason.Valid {
		task.SpawnReason = api.SpawnReason(r.SpawnReason.String)
	}
	if r.FilesJson.Valid && r.FilesJson.String != "" && r.FilesJson.String != "null" {
		if err := db.UnmarshalJSON(r.FilesJson, &task.Files); err != nil {
			return nil, fmt.Errorf("worker job %s files: %w: %w", r.ID, db.ErrDamaged, err)
		}
	}
	if r.ScopeJson.Valid && r.ScopeJson.String != "" && r.ScopeJson.String != "null" {
		var scope api.TaskScope
		if err := db.UnmarshalJSON(r.ScopeJson, &scope); err != nil {
			return nil, fmt.Errorf("worker job %s scope: %w: %w", r.ID, db.ErrDamaged, err)
		}
		n := scope.Normalized()
		task.Scope = &n
	}
	if r.ResultJson.Valid && r.ResultJson.String != "" && r.ResultJson.String != "null" {
		var result api.WorkerResult
		if err := db.UnmarshalJSON(r.ResultJson, &result); err != nil {
			return nil, fmt.Errorf("worker job %s result: %w: %w", r.ID, db.ErrDamaged, err)
		}
		task.Result = &result
	}
	if r.FailureJson.Valid && r.FailureJson.String != "" && r.FailureJson.String != "null" {
		var failure api.WorkerFailure
		if err := db.UnmarshalJSON(r.FailureJson, &failure); err != nil {
			return nil, fmt.Errorf("worker job %s failure: %w: %w", r.ID, db.ErrDamaged, err)
		}
		task.Failure = &failure
	}
	if err := reader.resolveWorkerWorkspace(r, &task); err != nil {
		return nil, err
	}
	if ms := db.StringFromNull(r.MergeStatus); ms != "" {
		status := api.WorkerMergeStatus(ms)
		if err := api.ValidateWorkerMergeStatus(status); err != nil {
			return nil, fmt.Errorf("worker job %s: %w: %w", r.ID, db.ErrDamaged, err)
		}
		task.MergeStatus = status
	}
	if r.ToolLoopsUsed.Valid && r.ToolLoopsUsed.Int64 >= 0 {
		task.ToolLoopsUsed = int(r.ToolLoopsUsed.Int64)
	}
	if r.ToolCallsUsed.Valid && r.ToolCallsUsed.Int64 >= 0 {
		task.ToolCallsUsed = int(r.ToolCallsUsed.Int64)
	}
	var err error
	if err := loadWorkerPrerequisites(ctx, database, &task); err != nil {
		return nil, err
	}
	if err := loadWorkerRoundWire(ctx, database, &task); err != nil {
		return nil, err
	}
	task.Label = workeridentity.DisplayLabel(task.WorkerName, task.AgentType, workeridentity.WorkspaceKey(task.ProjectID, task.WorkerRecordID, task.ID))
	task.CreatedAt, err = db.ParseTime(r.CreatedAt)
	if err != nil {
		return nil, fmt.Errorf("worker job %s created_at: %w: %w", r.ID, db.ErrDamaged, err)
	}
	task.StartedAt, err = db.TimePtrFromNull(r.StartedAt)
	if err != nil {
		return nil, fmt.Errorf("worker job %s started_at: %w: %w", r.ID, db.ErrDamaged, err)
	}
	task.HeartbeatAt, err = db.TimePtrFromNull(r.HeartbeatAt)
	if err != nil {
		return nil, fmt.Errorf("worker job %s heartbeat_at: %w: %w", r.ID, db.ErrDamaged, err)
	}
	task.LeaseExpiresAt, err = db.TimePtrFromNull(r.LeaseExpiresAt)
	if err != nil {
		return nil, fmt.Errorf("worker job %s lease_expires_at: %w: %w", r.ID, db.ErrDamaged, err)
	}
	task.CompletedAt, err = db.TimePtrFromNull(r.CompletedAt)
	if err != nil {
		return nil, fmt.Errorf("worker job %s completed_at: %w: %w", r.ID, db.ErrDamaged, err)
	}
	return &task, nil
}

func loadWorkerPrerequisites(ctx context.Context, database db.DBTX, task *api.WorkerTask) error {
	rows, err := db.New(database).WorkerPrerequisiteStates(ctx, task.ID)
	if err != nil {
		return err
	}
	for _, row := range rows {
		mergeStatus := api.WorkerMergeStatus(db.StringFromNull(row.MergeStatus))
		if err := api.ValidateWorkerMergeStatus(mergeStatus); err != nil {
			return fmt.Errorf("worker prerequisite %s: %w: %w", row.ID, db.ErrDamaged, err)
		}
		upstream := api.WorkerTask{Status: api.WorkerStatus(row.Status), MergeStatus: mergeStatus}
		if err := db.UnmarshalJSON(row.ScopeJson, &upstream.Scope); err != nil {
			return fmt.Errorf("worker prerequisite %s scope: %w: %w", row.ID, db.ErrDamaged, err)
		}
		if err := db.UnmarshalJSON(row.ResultJson, &upstream.Result); err != nil {
			return fmt.Errorf("worker prerequisite %s result: %w: %w", row.ID, db.ErrDamaged, err)
		}
		task.AfterWorkers = append(task.AfterWorkers, row.ID)
		task.Dependencies = append(task.Dependencies, api.WorkerDependency{WorkerID: row.ID, State: api.WorkerOutputState(&upstream)})
	}
	return nil
}

func loadWorkerRoundWire(ctx context.Context, database db.DBTX, task *api.WorkerTask) error {
	q := db.New(database)
	round, err := q.GetWorkerRoundWireByJob(ctx, task.ID)
	switch {
	case err == nil:
		task.WorkerRecordID = round.WorkerRecordID
		task.WorkerName = round.WorkerName
		task.Round = int(round.Ordinal)
		if round.SettledAt != "" && round.ResultID != "" {
			task.ResultHandle = round.ResultID
			task.ResultDisposition = api.WorkerResultDisposition(workerrecords.ResultDisposition(round.ChangeState, round.CheckpointID, round.AccountedAt))
			task.ShelveReason = round.ShelveReason
		}
		if round.ReviewSubjectJson != "" {
			var subject struct {
				ResultID string `json:"result_id"`
			}
			if err := json.Unmarshal([]byte(round.ReviewSubjectJson), &subject); err != nil {
				return fmt.Errorf("worker job %s review subject: %w: %w", task.ID, db.ErrDamaged, err)
			}
			if subject.ResultID != "" {
				task.ReviewOf = subject.ResultID
			}
		}
	case !db.IsNoRows(err):
		return err
	}
	if task.Status != api.WorkerStatusWaiting {
		return nil
	}
	lease, err := q.GetArmedWorkerWaitLease(ctx, db.NullString(task.ID))
	switch {
	case err == nil:
		task.ParkedReason = lease.Reason
		task.ParkedUntilAt = lease.DeadlineAt
	case !db.IsNoRows(err):
		return err
	}
	return nil
}
