package jobstate

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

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
	// Facts names the parts that hold such a value.
	Facts []string
	Err   error
}

// The parts of a job that can be damaged.
const (
	factScope         = "scope"
	factFiles         = "files"
	factResult        = "result"
	factFailure       = "failure"
	factWorkspace     = "workspace"
	factLanding       = "landing"
	factPrerequisites = "prerequisites"
	factTimes         = "times"
)

func (e *DamagedError) add(fact string, err error) {
	if err == nil {
		return
	}
	if !slices.Contains(e.Facts, fact) {
		e.Facts = append(e.Facts, fact)
	}
	e.Err = errors.Join(e.Err, err)
}

func (e *DamagedError) Error() string {
	return fmt.Sprintf("worker job %s is damaged (%s): %v", e.Task.ID, strings.Join(e.Facts, ", "), e.Err)
}
func (e *DamagedError) Unwrap() error { return e.Err }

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
	damage := DamagedError{Task: &task}
	scope, scopeDamage := scopeFromRow(r.ScopeJson)
	damage.add(factScope, scopeDamage)
	task.Scope = scope
	for _, stored := range []struct {
		fact string
		raw  sql.NullString
		into any
	}{
		{factFiles, r.FilesJson, &task.Files}, {factResult, r.ResultJson, &task.Result}, {factFailure, r.FailureJson, &task.Failure},
	} {
		if err := db.UnmarshalJSON(stored.raw, stored.into); err != nil {
			damage.add(stored.fact, fmt.Errorf("worker %s: %w", stored.fact, err))
		}
	}
	if err := loadWorkerRoundWire(ctx, database, &task); err != nil {
		return nil, err
	}
	references, err := reader.resolveWorkerWorkspace(r, &task, scopeDamage == nil)
	if err != nil {
		return nil, err
	}
	damage.add(factWorkspace, references)
	if ms := db.StringFromNull(r.MergeStatus); ms != "" {
		status := api.WorkerMergeStatus(ms)
		if err := api.ValidateWorkerMergeStatus(status); err != nil {
			damage.add(factLanding, err)
		} else {
			task.MergeStatus = status
		}
	}
	if r.ToolLoopsUsed.Valid && r.ToolLoopsUsed.Int64 >= 0 {
		task.ToolLoopsUsed = int(r.ToolLoopsUsed.Int64)
	}
	if r.ToolCallsUsed.Valid && r.ToolCallsUsed.Int64 >= 0 {
		task.ToolCallsUsed = int(r.ToolCallsUsed.Int64)
	}
	upstream, err := loadWorkerPrerequisites(ctx, database, &task)
	if err != nil {
		return nil, err
	}
	damage.add(factPrerequisites, upstream)
	task.Label = workeridentity.DisplayLabel(task.WorkerName, task.AgentType, workeridentity.WorkspaceKey(task.ProjectID, task.WorkerRecordID, task.ID))
	task.CreatedAt, err = db.ParseTime(r.CreatedAt)
	damage.add(factTimes, err)
	for _, at := range []struct {
		into *(*time.Time)
		from sql.NullString
	}{
		{&task.StartedAt, r.StartedAt}, {&task.HeartbeatAt, r.HeartbeatAt},
		{&task.LeaseExpiresAt, r.LeaseExpiresAt}, {&task.CompletedAt, r.CompletedAt},
	} {
		*at.into, err = db.TimePtrFromNull(at.from)
		damage.add(factTimes, err)
	}
	if damage.Err != nil {
		return nil, &damage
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

// loadWorkerPrerequisites reports an unusable upstream job as damage, apart from a failed read.
func loadWorkerPrerequisites(ctx context.Context, database db.DBTX, task *api.WorkerTask) (damage, err error) {
	rows, err := db.New(database).WorkerPrerequisiteStates(ctx, task.ID)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		mergeStatus := api.WorkerMergeStatus(db.StringFromNull(row.MergeStatus))
		if err := api.ValidateWorkerMergeStatus(mergeStatus); err != nil {
			damage = errors.Join(damage, fmt.Errorf("worker prerequisite %s: %w", row.ID, err))
			continue
		}
		upstream := api.WorkerTask{Status: api.WorkerStatus(row.Status), MergeStatus: mergeStatus}
		if upstream.Scope, err = scopeFromRow(row.ScopeJson); err != nil {
			damage = errors.Join(damage, err)
			continue
		}
		if err := db.UnmarshalJSON(row.ResultJson, &upstream.Result); err != nil {
			damage = errors.Join(damage, err)
			continue
		}
		task.AfterWorkers = append(task.AfterWorkers, row.ID)
		task.Dependencies = append(task.Dependencies, api.WorkerDependency{WorkerID: row.ID, State: api.WorkerOutputState(&upstream)})
	}
	return damage, nil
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
