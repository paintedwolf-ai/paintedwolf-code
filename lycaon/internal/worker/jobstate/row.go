package jobstate

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/workeridentity"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// DamagedError is a job that was read but holds a value the host cannot use. Another read gives
// the same answer. Task carries what is readable: enough to show the worker and to stop it, not
// to decide anything about its result.
type DamagedError struct {
	Task *api.WorkerTask
	Err  error
}

func (e *DamagedError) Error() string {
	return fmt.Sprintf("worker job %s is damaged: %v", e.Task.ID, e.Err)
}
func (e *DamagedError) Unwrap() error { return e.Err }

// Is reports the job as a damaged stored value, whichever of its values it is.
func (e *DamagedError) Is(target error) bool { return target == db.ErrDamaged }

// StoppableTask carries the readable identity, state, claim, and workspace of a
// worker job — including a damaged one — without its scope, so stop and
// settlement paths cannot infer a scope from an unreadable job.
type StoppableTask struct {
	ID                    string
	ProjectID             string
	ParentSessionID       string
	ChildSessionID        string
	AgentType             string
	WorkflowRunID         string
	WorkflowPhase         string
	WorkflowWorkID        string
	WorkerRecordID        string
	ExecutionTarget       api.ExecutionTarget
	Status                api.WorkerStatus
	ClaimedBy             string
	ClaimToken            string
	Attempt               int
	WorkspacePath         string
	WorkspaceRootID       string
	WorkspaceRoot         string
	WorkspaceBaselinePath string
	WorkspaceOverlayPath  string
	OverlayID             string
	Files                 []string
	Result                *api.WorkerResult
	Error                 string
}

// StoppableFromTask projects a healthy WorkerTask into a StoppableTask without scope.
func StoppableFromTask(task *api.WorkerTask) *StoppableTask {
	if task == nil {
		return nil
	}
	return &StoppableTask{
		ID:                    task.ID,
		ProjectID:             task.ProjectID,
		ParentSessionID:       task.ParentSessionID,
		ChildSessionID:        task.ChildSessionID,
		AgentType:             task.AgentType,
		WorkflowRunID:         task.WorkflowRunID,
		WorkflowPhase:         task.WorkflowPhase,
		WorkflowWorkID:        task.WorkflowWorkID,
		WorkerRecordID:        task.WorkerRecordID,
		ExecutionTarget:       task.ExecutionTarget,
		Status:                task.Status,
		ClaimedBy:             task.ClaimedBy,
		ClaimToken:            task.ClaimToken,
		Attempt:               task.Attempt,
		WorkspacePath:         task.WorkspacePath,
		WorkspaceRootID:       task.WorkspaceRootID,
		WorkspaceRoot:         task.WorkspaceRoot,
		WorkspaceBaselinePath: task.WorkspaceBaselinePath,
		WorkspaceOverlayPath:  task.WorkspaceOverlayPath,
		OverlayID:             task.OverlayID,
		Files:                 slices.Clone(task.Files),
		Result:                task.Result,
		Error:                 task.Error,
	}
}

// ReadableForStop unwraps a healthy task or DamagedError into a StoppableTask
// without exposing any Scope field to stop or cleanup paths.
func ReadableForStop(task *api.WorkerTask, err error) (*StoppableTask, bool, error) {
	if err == nil {
		return StoppableFromTask(task), false, nil
	}
	var damaged *DamagedError
	if errors.As(err, &damaged) && damaged.Task != nil {
		return StoppableFromTask(damaged.Task), true, nil
	}
	return nil, false, err
}

// ReadableTask unwraps a DamagedError into its readable task projection so
// callers that display, stop, or settle a job can proceed without guessing the
// unreadable fields. Non-damage read errors are returned unchanged.
func ReadableTask(task *api.WorkerTask, err error) (*api.WorkerTask, bool, error) {
	if err == nil {
		return task, false, nil
	}
	var damaged *DamagedError
	if errors.As(err, &damaged) && damaged.Task != nil {
		return damaged.Task, true, nil
	}
	return nil, false, err
}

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
	_ = db.UnmarshalJSON(r.FilesJson, &task.Files)
	scope, damage := scopeFromRow(r.ScopeJson)
	task.Scope = scope
	_ = db.UnmarshalJSON(r.ResultJson, &task.Result)
	var failure api.WorkerFailure
	if err := db.UnmarshalJSON(r.FailureJson, &failure); err == nil && r.FailureJson.Valid && r.FailureJson.String != "" && r.FailureJson.String != "null" {
		task.Failure = &failure
	}
	if err := reader.resolveWorkerWorkspace(r, &task); err != nil {
		return nil, err
	}
	if ms := db.StringFromNull(r.MergeStatus); ms != "" {
		status := api.WorkerMergeStatus(ms)
		if err := api.ValidateWorkerMergeStatus(status); err != nil {
			return nil, fmt.Errorf("worker job %s: %w", r.ID, err)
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
		return nil, err
	}
	task.StartedAt, err = db.TimePtrFromNull(r.StartedAt)
	if err != nil {
		return nil, err
	}
	task.HeartbeatAt, err = db.TimePtrFromNull(r.HeartbeatAt)
	if err != nil {
		return nil, err
	}
	task.LeaseExpiresAt, err = db.TimePtrFromNull(r.LeaseExpiresAt)
	if err != nil {
		return nil, err
	}
	task.CompletedAt, err = db.TimePtrFromNull(r.CompletedAt)
	if err != nil {
		return nil, err
	}
	if damage != nil {
		return nil, &DamagedError{Task: &task, Err: damage}
	}
	return &task, nil
}

// scopeFromRow reports a scope that does not say whether the worker may write as damage.
func scopeFromRow(raw sql.NullString) (*api.TaskScope, error) {
	var scope *api.TaskScope
	if err := db.UnmarshalJSON(raw, &scope); err != nil {
		return nil, fmt.Errorf("worker scope: %w", err)
	}
	if scope == nil {
		return nil, nil
	}
	if scope.Mode != "" && !slices.Contains(api.AllTaskScopeModeValues(), scope.Mode) {
		return nil, fmt.Errorf("worker scope: unknown mode %q", scope.Mode)
	}
	normalized := scope.Normalized()
	return &normalized, nil
}

func loadWorkerPrerequisites(ctx context.Context, database db.DBTX, task *api.WorkerTask) error {
	rows, err := db.New(database).WorkerPrerequisiteStates(ctx, task.ID)
	if err != nil {
		return err
	}
	for _, row := range rows {
		mergeStatus := api.WorkerMergeStatus(db.StringFromNull(row.MergeStatus))
		if err := api.ValidateWorkerMergeStatus(mergeStatus); err != nil {
			return fmt.Errorf("worker prerequisite %s: %w", row.ID, err)
		}
		upstream := api.WorkerTask{Status: api.WorkerStatus(row.Status), MergeStatus: mergeStatus}
		if upstream.Scope, err = scopeFromRow(row.ScopeJson); err != nil {
			return err
		}
		if err := db.UnmarshalJSON(row.ResultJson, &upstream.Result); err != nil {
			return err
		}
		task.AfterWorkers = append(task.AfterWorkers, row.ID)
		task.Dependencies = append(task.Dependencies, api.WorkerDependency{
			WorkerID: row.ID,
			State: api.WorkerAssignmentState(api.WorkerAssignmentFacts{
				LatestJob:            &upstream,
				LatestRoundUnsettled: row.LatestRoundUnsettled != 0,
				HasUnlandedChanges:   row.HasUnlandedChanges != 0,
				LatestChangedState:   row.LatestChangedState,
			}),
		})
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
		if (round.NextRound.Valid && round.NextRound.Int64 > 0) || round.NextRefused != "" {
			if task.Result == nil {
				task.Result = &api.WorkerResult{}
			}
			if round.NextRound.Valid && round.NextRound.Int64 > 0 {
				task.Result.NextRound = int(round.NextRound.Int64)
			}
			if round.NextRefused != "" {
				task.Result.NextRefused = api.WorkerRoundNextRefused(round.NextRefused)
			}
		}
		if round.SettledAt != "" && round.ResultID != "" {
			task.ResultHandle = round.ResultID
			task.ResultDisposition = api.WorkerResultDisposition(workerrecords.ResultDisposition(round.ChangeState, round.CheckpointID, round.AccountedAt))
			task.ShelveReason = round.ShelveReason
		}
		if round.ReviewSubjectJson != "" {
			var subject struct {
				ResultID string `json:"result_id"`
			}
			if json.Unmarshal([]byte(round.ReviewSubjectJson), &subject) == nil && subject.ResultID != "" {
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
