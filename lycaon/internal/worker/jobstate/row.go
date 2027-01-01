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

// FromRow maps a generated worker_jobs row onto the wire type. A job whose scope, files or result
// cannot be read is still returned, with a failure that says so. One whose merge phase, dates or
// folder cannot be read is a DamagedError that carries the rest.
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
	roots, rootsErr := DecodeWorkspaceRoots(r.WorkspaceRootsJson)
	if rootsErr != nil && claiming {
		return nil, fmt.Errorf("%w for job %s workspace roots: %w", ErrUnreadableAssignment, r.ID, rootsErr)
	}
	task.WorkspaceRoots = roots
	var damage []error
	if rootsErr != nil {
		damage = append(damage, fmt.Errorf("workspace roots: %w", rootsErr))
	}
	assignmentErr := errors.Join(readFiles(&task, r.FilesJson), readOutput(&task, r.ScopeJson, r.MergeStatus, r.ResultJson))
	if assignmentErr != nil && claiming {
		return nil, fmt.Errorf("%w for job %s: %w", ErrUnreadableAssignment, r.ID, assignmentErr)
	}
	// An unknown phase cannot cross the wire or be omitted as if no overlay existed.
	if errors.Is(assignmentErr, errInvalidMerge) {
		damage = append(damage, fmt.Errorf("%w: %w", ErrUnreadableAssignment, assignmentErr))
		task.MergeStatus, task.MergeStatusUnreadable = "", true
	}
	var failure api.WorkerFailure
	if err := db.UnmarshalJSON(r.FailureJson, &failure); err != nil {
		task.Failure = ReviewFailure(nil, task.Error, fmt.Errorf("worker failure: %w", err))
		task.Error = task.Failure.Message
	} else if r.FailureJson.Valid && r.FailureJson.String != "" && r.FailureJson.String != "null" {
		task.Failure = &failure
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
	sayUnsavedChanges(&task)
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

// sayUnsavedChanges adds the result's sentence on unsaved changes to the failure. Only the result stores
// it, because it changes when the files move.
func sayUnsavedChanges(task *api.WorkerTask) {
	if !task.Status.IsUnsuccessful() || task.Result == nil || task.Result.UnsavedChanges == "" {
		return
	}
	add := func(text string) string {
		if strings.Contains(text, task.Result.UnsavedChanges) {
			return text
		}
		return strings.TrimSpace(text + "\n\n" + task.Result.UnsavedChanges)
	}
	task.Error = add(task.Error)
	if task.Failure != nil && !strings.Contains(task.Result.UnsavedChanges, task.Failure.Message) {
		task.Failure.Message = add(task.Failure.Message)
	}
}

func readFiles(task *api.WorkerTask, raw sql.NullString) error {
	if !raw.Valid {
		return nil
	}
	files, err := workerrecords.StoredTextList(raw.String)
	if err != nil {
		return fmt.Errorf("worker files: %w", err)
	}
	task.Files = files
	return nil
}

func readOutput(task *api.WorkerTask, scope, merge, result sql.NullString) error {
	var scopeErr error
	task.Scope, scopeErr = storedScope(scope)
	task.MergeStatus = api.WorkerMergeStatus(db.StringFromNull(merge))
	mergeErr := api.ValidateWorkerMergeStatus(task.MergeStatus)
	if mergeErr != nil {
		mergeErr = fmt.Errorf("%w: %w", errInvalidMerge, mergeErr)
	}
	_, resultErr := readUnambiguous(result, "status", &task.Result)
	if resultErr != nil {
		task.Result = nil
	}
	return errors.Join(scopeErr, mergeErr, resultErr)
}

func storedScope(raw sql.NullString) (*api.TaskScope, error) {
	var scope *api.TaskScope
	present, err := readUnambiguous(raw, "mode", &scope)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", workerrecords.ErrInvalidScope, err)
	}
	if scope == nil {
		return nil, nil
	}
	// Only an omitted mode takes the default.
	if present && scope.Mode == "" {
		return nil, workerrecords.ErrInvalidScope
	}
	normalized := scope.Normalized()
	if !normalized.Mode.Valid() {
		return nil, workerrecords.ErrInvalidScope
	}
	return &normalized, nil
}

// readUnambiguous decodes a stored object whose field decides what other work
// may start, and reports whether the field is present. SQL reads the first field
// with exactly that name, a Go decode the last one in any case, so a value on
// which they could differ is damage.
func readUnambiguous(raw sql.NullString, field string, value any) (bool, error) {
	if err := db.UnmarshalJSON(raw, value); err != nil || raw.String == "" {
		return false, err
	}
	object := json.NewDecoder(strings.NewReader(raw.String))
	if start, err := object.Token(); err != nil || start == nil {
		return false, err
	}
	present := false
	for object.More() {
		name, err := object.Token()
		if err != nil {
			return false, err
		}
		var content json.RawMessage
		if err := object.Decode(&content); err != nil {
			return false, err
		}
		key, _ := name.(string)
		if !strings.EqualFold(key, field) {
			continue
		}
		if present || key != field {
			return false, fmt.Errorf("%w: ambiguous %s", db.ErrDamaged, field)
		}
		present = true
	}
	return present, nil
}

func loadWorkerPrerequisites(ctx context.Context, database db.DBTX, task *api.WorkerTask, claiming bool) error {
	rows, err := db.New(database).WorkerPrerequisiteStates(ctx, task.ID)
	if err != nil {
		return err
	}
	for _, row := range rows {
		fact := Prerequisite(row)
		if fact.Damage != nil {
			reason := fmt.Errorf("worker prerequisite %s: %w", row.ID, fact.Damage)
			if claiming {
				return fmt.Errorf("%w: %w", ErrUnreadableAssignment, reason)
			}
			task.Failure = ReviewFailure(task.Failure, task.Error, reason)
			task.Error = task.Failure.Message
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

// Reasons of a dependency that its coordinator is told about.
const (
	PrerequisiteFailed   = "failed"
	PrerequisiteClosed   = "closed"
	PrerequisiteRejected = "rejected"
	PrerequisiteShelved  = "shelved"
)

// Prerequisite evaluates one effective round. A worker can be instructed
// again, so only closure or a settled refusal warrants a notice for it.
func Prerequisite(row db.WorkerPrerequisiteStatesRow) Dependency {
	upstream := api.WorkerTask{Status: api.WorkerStatus(row.Status)}
	if err := readOutput(&upstream, row.ScopeJson, row.MergeStatus, row.ResultJson); err != nil {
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
			fact.Reason = PrerequisiteClosed
		} else if row.LatestRoundUnsettled == 0 && row.LatestChangedState == "shelved" && satisfiesDependents(upstream) {
			fact.Reason = PrerequisiteShelved
		} else if row.LatestRoundUnsettled == 0 && (row.LatestChangedState == "rejected" || upstream.MergeStatus.IsRefused()) {
			fact.Reason = PrerequisiteRejected
		}
	case upstream.Status.IsUnsuccessful() || (upstream.Status == api.WorkerStatusComplete && !satisfiesDependents(upstream)):
		fact.Reason = PrerequisiteFailed
	case fact.State == api.WorkerDependencyStateBlocked:
		fact.Reason = PrerequisiteRejected
	}
	return fact
}

func satisfiesDependents(job api.WorkerTask) bool {
	return job.Status == api.WorkerStatusComplete && api.WorkerSummaryStatus(job.Result.Status).IsSatisfiesDependents()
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
