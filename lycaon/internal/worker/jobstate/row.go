package jobstate

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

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
// When any stored field on the row cannot be decoded, FromRow returns a
// DamagedError wrapping db.ErrDamaged alongside the readable portion of the
// task. Database errors are returned directly.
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
	var damage []error
	if r.FilesJson.Valid {
		files, err := workerrecords.StoredTextList(r.FilesJson.String)
		if err != nil {
			damage = append(damage, fmt.Errorf("files: %w", err))
		} else {
			task.Files = files
		}
	}
	assignmentErr := readOutput(&task, r.ScopeJson, r.ResultJson, r.MergeStatus)
	if assignmentErr != nil {
		damage = append(damage, assignmentErr)
	}
	if r.FailureJson.Valid && r.FailureJson.String != "" && r.FailureJson.String != "null" {
		var failure api.WorkerFailure
		if err := db.UnmarshalJSON(r.FailureJson, &failure); err != nil {
			damage = append(damage, fmt.Errorf("failure: %w", err))
		} else {
			task.Failure = &failure
		}
	}
	if err := reader.resolveWorkerWorkspace(r, &task); err != nil {
		if !db.IsDamaged(err) {
			return nil, err
		}
		damage = append(damage, err)
	}
	if task.Status.IsUnsuccessful() && task.MergeStatus == api.WorkerMergeStatusAborted && task.Result != nil && task.Result.UnsavedChanges != "" {
		task.KeptWorkspace = task.WorkspaceRoot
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
	if createdAt, err := db.ParseTime(r.CreatedAt); err != nil {
		damage = append(damage, fmt.Errorf("created_at: %w", err))
	} else {
		task.CreatedAt = createdAt
	}
	if startedAt, err := db.TimePtrFromNull(r.StartedAt); err != nil {
		damage = append(damage, fmt.Errorf("started_at: %w", err))
	} else {
		task.StartedAt = startedAt
	}
	if _, err := db.TimePtrFromNull(r.HeartbeatAt); err != nil {
		damage = append(damage, fmt.Errorf("heartbeat_at: %w", err))
	}
	if leaseExpiresAt, err := db.TimePtrFromNull(r.LeaseExpiresAt); err != nil {
		damage = append(damage, fmt.Errorf("lease_expires_at: %w", err))
	} else {
		task.LeaseExpiresAt = leaseExpiresAt
	}
	if completedAt, err := db.TimePtrFromNull(r.CompletedAt); err != nil {
		damage = append(damage, fmt.Errorf("completed_at: %w", err))
	} else {
		task.CompletedAt = completedAt
	}
	if len(damage) > 0 {
		return nil, &DamagedError{Task: &task, Err: errors.Join(damage...)}
	}
	return &task, nil
}

// storedOutput checks the discriminator before relying on the typed value.
// A struct decode folds case and takes the last occurrence. A map also
// loses duplicates, so inspect the original top-level names in order.
func storedOutput[T api.TaskScope | api.WorkerResult](raw sql.NullString, field string) (*T, bool, error) {
	var value *T
	if err := db.UnmarshalJSON(raw, &value); err != nil || value == nil {
		return nil, false, err
	}
	f, ok := reflect.TypeFor[T]().FieldByName(field)
	name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
	if !ok || name == "" || name == "-" {
		return nil, false, fmt.Errorf("missing JSON name for %T.%s", *value, field)
	}
	d := json.NewDecoder(strings.NewReader(raw.String))
	if _, err := d.Token(); err != nil {
		return nil, false, err
	}
	var present bool
	var skip json.RawMessage
	for d.More() {
		token, err := d.Token()
		if err != nil {
			return nil, false, err
		}
		key, ok := token.(string)
		if !ok {
			return nil, false, errors.New("expected an object key")
		}
		if strings.EqualFold(key, name) {
			if present || key != name {
				return nil, false, fmt.Errorf("ambiguous or misnamed %s", name)
			}
			present = true
		}
		if err := d.Decode(&skip); err != nil {
			return nil, false, err
		}
	}
	return value, present, nil
}

// Only an omitted mode inherits the default. Null and empty are damage.
func scopeFromRow(raw sql.NullString) (*api.TaskScope, error) {
	scope, present, err := storedOutput[api.TaskScope](raw, "Mode")
	if err != nil {
		return nil, fmt.Errorf("worker scope: %w", err)
	}
	if scope == nil {
		return nil, nil
	}
	if present && !slices.Contains(api.AllTaskScopeModeValues(), scope.Mode) {
		return nil, fmt.Errorf("worker scope: unknown mode %q", scope.Mode)
	}
	normalized := scope.Normalized()
	return &normalized, nil
}

func readOutput(task *api.WorkerTask, rawScope, rawResult, rawMerge sql.NullString) error {
	var damage []error
	scope, err := scopeFromRow(rawScope)
	if err != nil {
		damage = append(damage, err)
	} else {
		task.Scope = scope
	}
	result, _, err := storedOutput[api.WorkerResult](rawResult, "Status")
	if err != nil {
		damage = append(damage, fmt.Errorf("result: %w", err))
	} else {
		task.Result = result
	}
	merge := api.WorkerMergeStatus(db.StringFromNull(rawMerge))
	if err := api.ValidateWorkerMergeStatus(merge); err != nil {
		damage = append(damage, err)
	} else {
		task.MergeStatus = merge
	}
	return errors.Join(damage...)
}

func loadWorkerPrerequisites(ctx context.Context, database db.DBTX, task *api.WorkerTask, claiming bool) error {
	rows, err := db.New(database).WorkerPrerequisiteStates(ctx, db.WorkerPrerequisiteStatesParams{ConsumerID: task.ID})
	if err != nil {
		return err
	}
	for _, row := range rows {
		fact := Prerequisite(row)
		if fact.Damage != nil && claiming {
			return fmt.Errorf("%w: %w", ErrUnreadableAssignment, fact.Damage)
		}
		task.AfterWorkers = append(task.AfterWorkers, row.ID)
		task.Dependencies = append(task.Dependencies, api.WorkerDependency{WorkerID: row.ID, State: fact.State})
	}
	return nil
}

// Dependency records both the admission state and any cause for notifying
// the coordinator, from the same observation of the effective producer.
type Dependency struct {
	State  api.WorkerDependencyState
	Reason string
	Damage error
}

// Prerequisite evaluates one effective round. A worker can be instructed
// again, so only closure or a settled refusal warrants a notice for it.
func Prerequisite(row db.WorkerPrerequisiteStatesRow) Dependency {
	upstream := api.WorkerTask{Status: api.WorkerStatus(row.Status)}
	if err := readOutput(&upstream, row.ScopeJson, row.ResultJson, row.MergeStatus); err != nil {
		return Dependency{State: api.WorkerDependencyStateUnreadable, Damage: err}
	}
	if upstream.Status == api.WorkerStatusComplete && upstream.Result == nil {
		return Dependency{State: api.WorkerDependencyStateUnreadable, Damage: fmt.Errorf("%w: missing producer result", db.ErrDamaged)}
	}
	if upstream.Result != nil {
		if _, declared := upstream.Result.DeclaredStatus(); !declared {
			return Dependency{State: api.WorkerDependencyStateUnreadable, Damage: fmt.Errorf("%w: unknown producer result status", db.ErrDamaged)}
		}
	}
	if _, _, err := workerrecords.DecodeReviewSubject(row.CurrentJobID, row.ReviewSubjectJson); err != nil {
		return Dependency{State: api.WorkerDependencyStateUnreadable, Damage: err}
	}
	fact := Dependency{State: api.WorkerAssignmentState(api.WorkerAssignmentFacts{
		LatestJob: &upstream, LatestRoundUnsettled: row.LatestRoundUnsettled != 0,
		HasUnlandedChanges: row.HasUnlandedChanges != 0, LatestChangedState: row.LatestChangedState,
	})}
	switch {
	case fact.State == api.WorkerDependencyStateReady:
		return fact
	case row.WorkerID != "":
		if row.ClosedAt.Valid {
			fact.Reason = "closed"
		} else if row.LatestRoundUnsettled == 0 && row.LatestChangedState == "shelved" {
			fact.Reason = "shelved"
		} else if row.LatestRoundUnsettled == 0 && (row.LatestChangedState == "rejected" || upstream.MergeStatus.IsRefused()) {
			fact.Reason = "rejected"
		}
	case upstream.Status.IsUnsuccessful() || (upstream.Status == api.WorkerStatusComplete && !api.WorkerSummaryStatus(upstream.Result.Status).IsSucceeded()):
		fact.Reason = "failed"
	case fact.State == api.WorkerDependencyStateBlocked:
		fact.Reason = "rejected"
	}
	return fact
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
