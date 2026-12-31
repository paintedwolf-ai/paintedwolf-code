package jobstate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/workeridentity"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// DamagedError is a job that was read but holds a value the host cannot use.
// Task carries what is readable: enough to name the worker and to stop it, not
// to decide anything about its result.
type DamagedError struct {
	Task *api.WorkerTask
	Err  error
}

func (e *DamagedError) Error() string {
	return fmt.Sprintf("worker job %s is damaged: %v", e.Task.ID, e.Err)
}

func (e *DamagedError) Unwrap() error { return e.Err }

func (e *DamagedError) Is(target error) bool { return target == db.ErrDamaged }

// ReadableTask gives the readable part of a damaged job, marked unreadable.
// Every other read error stays one.
func ReadableTask(task *api.WorkerTask, err error) (*api.WorkerTask, error) {
	if damaged, ok := errors.AsType[*DamagedError](err); ok {
		return damaged.Task, nil
	}
	return task, err
}

// FromRow maps a generated worker_jobs row onto the wire type. A job whose merge
// status, dates or folder cannot be read is a DamagedError.
func (reader Reader) FromRow(ctx context.Context, database db.DBTX, r db.WorkerJobs) (*api.WorkerTask, error) {
	return reader.fromRow(ctx, database, r, false)
}

var errInvalidMerge = errors.New("invalid worker merge phase")

var ErrUnreadableAssignment = errors.New("worker assignment cannot be read")

// ForClaim requires a readable assignment before the claim can commit.
// Lists and cancellation still need the job that owns a damaged assignment.
func (reader Reader) ForClaim(ctx context.Context, database db.DBTX, r db.WorkerJobs) (*api.WorkerTask, error) {
	return reader.fromRow(ctx, database, r, true)
}

func (reader Reader) fromRow(ctx context.Context, database db.DBTX, r db.WorkerJobs, claiming bool) (*api.WorkerTask, error) {
	task := api.WorkerTask{
		ID:              r.ID,
		ProjectID:       r.ProjectID,
		WorkspacePath:   r.WorkspacePath,
		ExecutionTarget: api.ExecutionTarget(r.ExecutionTarget),
		AgentType:       r.AgentType,
		Status:          api.WorkerStatus(r.Status),
		HoldReason:      r.HoldReason,
		WorkerFolders:   api.WorkerFolders{IsolatedWorkspace: r.IsolatedWorkspace != 0},
		WorkspaceRootID: db.StringFromNull(r.WorkspaceRootID),
		OverlayID:       db.StringFromNull(r.OverlayID),
		DelegationID:    db.StringFromNull(r.DelegationID),
		LegID:           db.StringFromNull(r.LegID),
		ParentSessionID: db.StringFromNull(r.ParentSessionID),
		SourceCall:      api.WorkerSourceCall{ID: r.SourceToolCallID, ArgsDigest: r.SourceArgsDigest},
		ChildSessionID:  db.StringFromNull(r.ChildSessionID),
		WorkflowRunID:   db.StringFromNull(r.WorkflowRunID),
		WorkflowPhase:   r.WorkflowPhase,
		WorkflowWorkID:  r.WorkflowWorkID,
		RunnerID:        db.StringFromNull(r.RunnerID),
		ClaimedBy:       db.StringFromNull(r.ClaimedBy),
		ClaimToken:      db.StringFromNull(r.ClaimToken),
		Attempt:         int(r.Attempt),
		Prompt:          r.Prompt,
		Brief:           r.Brief,
		Error:           db.StringFromNull(r.Error),
	}
	if r.SpawnReason.Valid {
		task.SpawnReason = api.SpawnReason(r.SpawnReason.String)
	}
	_ = db.UnmarshalJSON(r.FilesJson, &task.Files)
	assignmentErr := readOutput(&task, r.ScopeJson, r.MergeStatus, r.ResultJson)
	var damage []error
	// An unknown phase cannot cross the wire or be omitted as if no overlay existed.
	if errors.Is(assignmentErr, errInvalidMerge) {
		damage = append(damage, fmt.Errorf("%w: %w", ErrUnreadableAssignment, assignmentErr))
		task.MergeStatus, task.MergeStatusUnreadable = "", true
	}
	if assignmentErr != nil && claiming {
		return nil, fmt.Errorf("%w for job %s: %w", ErrUnreadableAssignment, r.ID, assignmentErr)
	}
	var failure api.WorkerFailure
	if err := db.UnmarshalJSON(r.FailureJson, &failure); err == nil && r.FailureJson.Valid && r.FailureJson.String != "" && r.FailureJson.String != "null" {
		task.Failure = &failure
	}
	if err := reader.resolveWorkerWorkspace(r, &task); errors.Is(err, db.ErrDamaged) {
		damage = append(damage, err)
	} else if err != nil {
		return nil, err
	}
	if r.ToolLoopsUsed.Valid && r.ToolLoopsUsed.Int64 >= 0 {
		task.ToolLoopsUsed = int(r.ToolLoopsUsed.Int64)
	}
	if r.ToolCallsUsed.Valid && r.ToolCallsUsed.Int64 >= 0 {
		task.ToolCallsUsed = int(r.ToolCallsUsed.Int64)
	}
	if assignmentErr != nil {
		task.Failure = ReviewFailure(task.Failure, task.Error, assignmentErr)
		task.Error = task.Failure.Message
	}
	if err := loadWorkerPrerequisites(ctx, database, &task, claiming); err != nil {
		return nil, err
	}
	round, roundUnreadable, err := loadWorkerRoundWire(ctx, database, &task, claiming)
	if err != nil {
		return nil, err
	}
	task.WorkspaceKind = workerrecords.JobWorkPlace(workerrecords.JobWorkPlaceInput{
		Task:       &task,
		Round:      round,
		Unreadable: assignmentErr != nil || roundUnreadable,
	}).Kind
	task.Label = workeridentity.DisplayLabel(task.WorkerName, task.AgentType, workeridentity.WorkspaceKey(task.ProjectID, task.WorkerRecordID, task.ID))
	var dates [4]error
	task.CreatedAt, dates[0] = db.ParseTime(r.CreatedAt)
	task.StartedAt, dates[1] = db.TimePtrFromNull(r.StartedAt)
	task.LeaseExpiresAt, dates[2] = db.TimePtrFromNull(r.LeaseExpiresAt)
	task.CompletedAt, dates[3] = db.TimePtrFromNull(r.CompletedAt)
	if err := errors.Join(append(damage, dates[:]...)...); err != nil {
		task.WorkspaceKind = api.WorkerWorkspaceKindUnreadable
		task.Failure = ReviewFailure(task.Failure, task.Error, err)
		task.Error = task.Failure.Message
		return nil, &DamagedError{Task: &task, Err: err}
	}
	return &task, nil
}

func readOutput(task *api.WorkerTask, scope, merge, result sql.NullString) error {
	var scopeErr error
	task.Scope, scopeErr = storedScope(scope)
	task.MergeStatus = api.WorkerMergeStatus(db.StringFromNull(merge))
	mergeErr := api.ValidateWorkerMergeStatus(task.MergeStatus)
	if mergeErr != nil {
		mergeErr = fmt.Errorf("%w: %w", errInvalidMerge, mergeErr)
	}
	resultErr := db.UnmarshalJSON(result, &task.Result)
	if resultErr != nil {
		task.Result = nil
	}
	return errors.Join(scopeErr, mergeErr, resultErr)
}

func storedScope(raw sql.NullString) (*api.TaskScope, error) {
	var scope *api.TaskScope
	if err := db.UnmarshalJSON(raw, &scope); err != nil {
		return nil, fmt.Errorf("%w: %w", workerrecords.ErrInvalidScope, err)
	}
	if scope == nil {
		return nil, nil
	}
	normalized := scope.Normalized()
	if !normalized.Mode.Valid() {
		return nil, workerrecords.ErrInvalidScope
	}
	return &normalized, nil
}

func loadWorkerPrerequisites(ctx context.Context, database db.DBTX, task *api.WorkerTask, claiming bool) error {
	rows, err := db.New(database).WorkerPrerequisiteStates(ctx, task.ID)
	if err != nil {
		return err
	}
	for _, row := range rows {
		upstream := api.WorkerTask{Status: api.WorkerStatus(row.Status)}
		outputErr := readOutput(&upstream, row.ScopeJson, row.MergeStatus, row.ResultJson)
		_, _, reviewErr := workerrecords.DecodeReviewSubject(row.CurrentJobID, row.ReviewSubjectJson)
		if err := errors.Join(outputErr, reviewErr); err != nil {
			reason := fmt.Errorf("worker prerequisite %s: %w", row.ID, err)
			if claiming {
				return fmt.Errorf("%w: %w", ErrUnreadableAssignment, reason)
			}
			upstream.WorkspaceKind = api.WorkerWorkspaceKindUnreadable
			task.Failure = ReviewFailure(task.Failure, task.Error, reason)
			task.Error = task.Failure.Message
		}
		task.AfterWorkers = append(task.AfterWorkers, row.ID)
		task.Dependencies = append(task.Dependencies, api.WorkerDependency{WorkerID: row.ID, State: api.WorkerOutputState(&upstream)})
	}
	return nil
}

func loadWorkerRoundWire(ctx context.Context, database db.DBTX, task *api.WorkerTask, claiming bool) (*workerrecords.Round, bool, error) {
	q := db.New(database)
	var loadedRound *workerrecords.Round
	unreadable := false
	round, err := q.GetWorkerRoundWireByJob(ctx, task.ID)
	switch {
	case err == nil:
		task.WorkerRecordID = round.WorkerRecordID
		task.WorkerName = round.WorkerName
		task.Round = int(round.Ordinal)
		loadedRound = &workerrecords.Round{
			WorkerID:      round.WorkerRecordID,
			Ordinal:       round.Ordinal,
			JobID:         task.ID,
			ReviewSubject: round.ReviewSubjectJson,
		}
		if round.SettledAt != "" && round.ResultID != "" {
			task.ResultHandle = round.ResultID
			task.ResultDisposition = api.WorkerResultDisposition(workerrecords.ResultDisposition(workerrecords.CurrentChange(round.ChangeState, round.UndoneAt), round.FileResult, round.AccountedAt))
			task.ShelveReason = round.ShelveReason
		}
		subject, review, err := workerrecords.DecodeReviewSubject(task.ID, round.ReviewSubjectJson)
		if err != nil {
			if claiming {
				return nil, true, fmt.Errorf("%w: %w", ErrUnreadableAssignment, err)
			}
			unreadable = true
			task.Failure = ReviewFailure(task.Failure, task.Error, err)
			task.Error = task.Failure.Message
		} else if review {
			task.ReviewOf = subject.ResultID
		}
	case !db.IsNoRows(err):
		return nil, true, err
	}
	if task.Status != api.WorkerStatusWaiting {
		return loadedRound, unreadable, nil
	}
	lease, err := q.GetArmedWorkerWaitLease(ctx, db.NullString(task.ID))
	switch {
	case err == nil:
		task.ParkedReason = lease.Reason
		task.ParkedUntilAt = lease.DeadlineAt
	case !db.IsNoRows(err):
		return nil, true, err
	}
	return loadedRound, unreadable, nil
}

// ReviewFailure keeps any earlier execution failure alongside the unreadable assignment.
func ReviewFailure(previous *api.WorkerFailure, raw string, err error) *api.WorkerFailure {
	var failure api.WorkerFailure
	if previous != nil {
		failure = *previous
	}
	var messages []string
	if failure.Message != "" {
		messages = append(messages, failure.Message)
	}
	if raw != "" && raw != failure.Message {
		messages = append(messages, raw)
	}
	failure.Message = strings.Join(append(messages, err.Error()), "\n")
	return &failure
}
