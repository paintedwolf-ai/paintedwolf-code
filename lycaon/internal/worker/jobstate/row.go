package jobstate

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/workeridentity"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// FromRow maps a generated worker_jobs row onto the wire type.
func (reader Reader) FromRow(ctx context.Context, database db.DBTX, r db.WorkerJobs) (*api.WorkerTask, error) {
	return reader.fromRow(ctx, database, r, false)
}

// ForClaim requires a readable assignment before the claim can commit.
// Lists and cancellation still need the job that owns a damaged assignment.
func (reader Reader) ForClaim(ctx context.Context, database db.DBTX, r db.WorkerJobs) (*api.WorkerTask, error) {
	return reader.fromRow(ctx, database, r, true)
}

func (reader Reader) fromRow(ctx context.Context, database db.DBTX, r db.WorkerJobs, claiming bool) (*api.WorkerTask, error) {
	task := api.WorkerTask{
		ID:                r.ID,
		ProjectID:         r.ProjectID,
		WorkspacePath:     r.WorkspacePath,
		ExecutionTarget:   api.ExecutionTarget(r.ExecutionTarget),
		AgentType:         r.AgentType,
		Status:          api.WorkerStatus(r.Status),
		HoldReason:      r.HoldReason,
		WorkerFolders:   api.WorkerFolders{IsolatedWorkspace: r.IsolatedWorkspace != 0},
		WorkspaceRootID: db.StringFromNull(r.WorkspaceRootID),
		OverlayID:         db.StringFromNull(r.OverlayID),
		DelegationID:      db.StringFromNull(r.DelegationID),
		LegID:             db.StringFromNull(r.LegID),
		ParentSessionID:   db.StringFromNull(r.ParentSessionID),
		SourceCall:        api.WorkerSourceCall{ID: r.SourceToolCallID, ArgsDigest: r.SourceArgsDigest},
		ChildSessionID:    db.StringFromNull(r.ChildSessionID),
		WorkflowRunID:     db.StringFromNull(r.WorkflowRunID),
		WorkflowPhase:     r.WorkflowPhase,
		WorkflowWorkID:    r.WorkflowWorkID,
		RunnerID:          db.StringFromNull(r.RunnerID),
		ClaimedBy:         db.StringFromNull(r.ClaimedBy),
		ClaimToken:        db.StringFromNull(r.ClaimToken),
		Attempt:           int(r.Attempt),
		Prompt:            r.Prompt,
		Brief:             r.Brief,
		Error:             db.StringFromNull(r.Error),
	}
	if r.SpawnReason.Valid {
		task.SpawnReason = api.SpawnReason(r.SpawnReason.String)
	}
	unreadable := false
	_ = db.UnmarshalJSON(r.FilesJson, &task.Files)
	var scope api.TaskScope
	if r.ScopeJson.Valid && r.ScopeJson.String != "" && r.ScopeJson.String != "null" {
		if err := db.UnmarshalJSON(r.ScopeJson, &scope); err == nil {
			n := scope.Normalized()
			task.Scope = &n
		} else {
			unreadable = true
		}
	}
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
	round, prep, roundUnreadable, err := loadWorkerRoundWire(ctx, database, &task, claiming)
	if err != nil {
		return nil, err
	}
	task.WorkspaceKind = workerrecords.JobWorkPlace(workerrecords.JobWorkPlaceInput{
		Task:        &task,
		Round:       round,
		Preparation: prep,
		Unreadable:  unreadable || roundUnreadable,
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
		if err := db.UnmarshalJSON(row.ScopeJson, &upstream.Scope); err != nil {
			return err
		}
		if err := db.UnmarshalJSON(row.ResultJson, &upstream.Result); err != nil {
			return err
		}
		task.AfterWorkers = append(task.AfterWorkers, row.ID)
		task.Dependencies = append(task.Dependencies, api.WorkerDependency{WorkerID: row.ID, State: api.WorkerOutputState(&upstream)})
	}
	return nil
}

func loadWorkerRoundWire(ctx context.Context, database db.DBTX, task *api.WorkerTask, claiming bool) (*workerrecords.Round, *workerrecords.Preparation, bool, error) {
	q := db.New(database)
	var loadedRound *workerrecords.Round
	var loadedPrep *workerrecords.Preparation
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
			task.ResultDisposition = api.WorkerResultDisposition(workerrecords.ResultDisposition(round.ChangeState, round.CheckpointID.String, round.AccountedAt))
			task.ShelveReason = round.ShelveReason
		}
		subject, review, err := workerrecords.DecodeReviewSubject(task.ID, round.ReviewSubjectJson)
		if err != nil {
			if claiming {
				return nil, nil, true, err
			}
			unreadable = true
			task.Failure = ReviewFailure(task.Failure, task.Error, err)
			task.Error = task.Failure.Message
		} else if review {
			task.ReviewOf = subject.ResultID
		}
		prep, prepErr := q.GetLatestWorkerWorkspacePreparation(ctx, round.WorkerRecordID)
		switch {
		case prepErr == nil:
			loadedPrep = &workerrecords.Preparation{
				SourceResultID:    db.StringFromNull(prep.SourceResultID),
				PreparationRef:    prep.PreparationRef,
				BindingGeneration: prep.BindingGeneration,
			}
		case !db.IsNoRows(prepErr):
			if claiming {
				return nil, nil, true, prepErr
			}
			unreadable = true
		}
	case !db.IsNoRows(err):
		return nil, nil, true, err
	}
	if task.Status != api.WorkerStatusWaiting {
		return loadedRound, loadedPrep, unreadable, nil
	}
	lease, err := q.GetArmedWorkerWaitLease(ctx, db.NullString(task.ID))
	switch {
	case err == nil:
		task.ParkedReason = lease.Reason
		task.ParkedUntilAt = lease.DeadlineAt
	case !db.IsNoRows(err):
		return nil, nil, true, err
	}
	return loadedRound, loadedPrep, unreadable, nil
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
