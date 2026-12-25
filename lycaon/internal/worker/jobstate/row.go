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

// Readable gives the readable part of a damaged job, and passes on every other answer.
func Readable(task *api.WorkerTask, err error) (*api.WorkerTask, error) {
	var damaged *DamagedError
	if errors.As(err, &damaged) {
		return damaged.Task, nil
	}
	return task, err
}

// Ended gives the readable part of a damaged job that failed or was stopped, and passes on every other
// answer. Its round is settled, so nothing is left to decide about it unless its landing state is what
// cannot be read.
func Ended(task *api.WorkerTask, found bool, err error) (*api.WorkerTask, bool, error) {
	var damaged *DamagedError
	if errors.As(err, &damaged) && damaged.Task.Status.IsUnsuccessful() && damaged.Task.MergeStatus != "" {
		return damaged.Task, true, nil
	}
	return task, found, err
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
