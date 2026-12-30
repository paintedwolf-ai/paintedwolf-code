package jobstate

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/workeridentity"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// ValidateWorkspaceRoots checks a recorded folder list as a whole:
// an empty list (older jobs) is valid; any non-empty list must give every
// entry a non-empty id and path, unique ids, and exactly one primary folder.
func ValidateWorkspaceRoots(roots []api.WorkerJobRoot) error {
	if len(roots) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(roots))
	primaries := 0
	for i, r := range roots {
		id := strings.TrimSpace(r.ID)
		path := strings.TrimSpace(r.Path)
		if id == "" || path == "" {
			return fmt.Errorf("workspace root %d missing id or path", i)
		}
		if _, dup := seen[id]; dup {
			return fmt.Errorf("duplicate workspace root id %q", id)
		}
		seen[id] = struct{}{}
		if r.IsPrimary {
			primaries++
		}
	}
	if primaries != 1 {
		return fmt.Errorf("workspace roots must name exactly one primary folder, got %d", primaries)
	}
	return nil
}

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
	if r.WorkspaceRootsJson != "" {
		if err := json.Unmarshal([]byte(r.WorkspaceRootsJson), &task.WorkspaceRoots); err != nil {
			return nil, fmt.Errorf("worker job %s workspace roots: %w", r.ID, err)
		}
		if err := ValidateWorkspaceRoots(task.WorkspaceRoots); err != nil {
			return nil, fmt.Errorf("worker job %s workspace roots: %w", r.ID, err)
		}
	}
	assignmentErr := readOutput(&task, r.ScopeJson, r.MergeStatus, r.ResultJson)
	// An unknown phase cannot cross the wire or be omitted as if no overlay existed.
	if assignmentErr != nil && (claiming || errors.Is(assignmentErr, errInvalidMerge)) {
		return nil, fmt.Errorf("%w for job %s: %w", ErrUnreadableAssignment, r.ID, assignmentErr)
	}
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
	task.CreatedAt, err = db.ParseTime(r.CreatedAt)
	if err != nil {
		return nil, err
	}
	task.StartedAt, err = db.TimePtrFromNull(r.StartedAt)
	if err != nil {
		return nil, err
	}
	task.LeaseExpiresAt, err = db.TimePtrFromNull(r.LeaseExpiresAt)
	if err != nil {
		return nil, err
	}
	task.CompletedAt, err = db.TimePtrFromNull(r.CompletedAt)
	return &task, err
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
		loadedRound = &workerrecords.Round{
			WorkerID:      round.WorkerRecordID,
			Ordinal:       round.Ordinal,
			JobID:         task.ID,
			ReviewSubject: round.ReviewSubjectJson,
		}
		if round.SettledAt != "" && round.ResultID != "" {
			task.ResultHandle = round.ResultID
			task.ResultDisposition = api.WorkerResultDisposition(workerrecords.ResultDisposition(round.ChangeState, round.FileResult, round.AccountedAt))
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
