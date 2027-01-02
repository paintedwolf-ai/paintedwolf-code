package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/timelayout"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type Commands struct {
	transactions *Transactions
	runs         *Runs
}

func (s *Commands) ReplayCommand(ctx context.Context, runID string, sourceRevision int64, kind, inputDigest string) (*api.WorkflowRun, bool, error) {
	stored, err := s.transactions.queries.GetWorkflowCommandByRevision(ctx, db.GetWorkflowCommandByRevisionParams{
		RunID: runID, SourceRevision: sourceRevision,
	})
	if db.IsNoRows(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if stored.Kind != kind || stored.InputDigest != inputDigest {
		return nil, false, fmt.Errorf("%w: run %s revision %d was consumed by another command", runstate.ErrRevisionConflict, runID, sourceRevision)
	}
	return decodeWorkflowCommandReceipt(stored.Kind, stored.InputDigest, stored.ResponseJson, stored.RejectionJson, kind, inputDigest)
}

func (s *Commands) ReplayCommandOperation(ctx context.Context, operationID, kind, inputDigest string) (*api.WorkflowRun, bool, error) {
	stored, err := s.transactions.queries.GetWorkflowCommandByOperation(ctx, operationID)
	if db.IsNoRows(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if stored.Kind != kind || stored.InputDigest != inputDigest {
		return nil, false, fmt.Errorf("%w: workflow operation %s was used for another command", runstate.ErrRevisionConflict, operationID)
	}
	return decodeWorkflowCommandReceipt(stored.Kind, stored.InputDigest, stored.ResponseJson, stored.RejectionJson, kind, inputDigest)
}

// CommitCommand commits mutation in a transaction of its own and announces it.
// When another command consumed the run's revision, it returns what the same
// command committed before, or the conflict.
func (s *Commands) CommitCommand(ctx context.Context, run *api.WorkflowRun, mutation runstate.CommandMutation) error {
	if run == nil {
		return errIncompleteCommand
	}
	sourceRevision := run.Revision
	tx, err := s.transactions.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	err = s.CommitCommandTx(ctx, tx, run, mutation)
	if errors.Is(err, runstate.ErrRevisionConflict) {
		_ = tx.Rollback()
		replayed, ok, replayErr := s.ReplayCommand(ctx, run.ID, sourceRevision, mutation.Kind, mutation.InputDigest)
		if replayErr != nil {
			return replayErr
		}
		if !ok {
			return err
		}
		*run = *replayed
		return nil
	}
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		run.Revision = sourceRevision
		return err
	}
	s.transactions.announce()
	return nil
}

// Announce delivers what a transaction with a CommitCommandTx wrote. The caller
// calls it once the transaction has committed.
func (s *Commands) Announce() { s.transactions.announce() }

var errIncompleteCommand = errors.New("complete workflow command required")

// CommitCommandTx commits mutation in the caller's transaction. A run at another
// revision is an ErrRevisionConflict, and nothing was written. After any error
// the caller rolls back.
func (s *Commands) CommitCommandTx(ctx context.Context, tx *sql.Tx, run *api.WorkflowRun, mutation runstate.CommandMutation) (err error) {
	if run == nil || mutation.OperationID == "" || mutation.Kind == "" || mutation.InputDigest == "" {
		return errIncompleteCommand
	}
	sourceRevision := run.Revision
	defer func() {
		if err != nil {
			run.Revision = sourceRevision
		}
	}()
	queries := db.New(tx)
	previous, err := queries.GetWorkflowRun(ctx, run.ID)
	if err != nil {
		return err
	}
	if run.UpdatedAt.IsZero() {
		run.UpdatedAt = time.Now().UTC()
	}
	failureJSON, err := db.MarshalJSON(run.Failure)
	if err != nil {
		return fmt.Errorf("encode workflow failure: %w", err)
	}
	var changed int64
	if mutation.Vars != nil {
		raw, marshalErr := json.Marshal(mutation.Vars)
		if marshalErr != nil {
			return marshalErr
		}
		changed, err = queries.CommitWorkflowRunState(ctx, db.CommitWorkflowRunStateParams{
			Status: string(run.Status), CurrentPhase: run.CurrentPhase, ProjectDir: mutation.ProjectDir,
			VarsJson: string(raw), PauseReason: db.NullString(run.PauseReason), FailureJson: failureJSON, UpdatedAt: timelayout.Format(run.UpdatedAt),
			PausedAt: db.NullTimePtr(run.PausedAt), CompletedAt: db.NullTimePtr(run.CompletedAt), ID: run.ID, Revision: sourceRevision,
		})
	} else {
		changed, err = queries.UpdateWorkflowRun(ctx, db.UpdateWorkflowRunParams{
			Status: string(run.Status), CurrentPhase: run.CurrentPhase, PauseReason: db.NullString(run.PauseReason),
			FailureJson: failureJSON, UpdatedAt: timelayout.Format(run.UpdatedAt), PausedAt: db.NullTimePtr(run.PausedAt),
			CompletedAt: db.NullTimePtr(run.CompletedAt), ID: run.ID, Revision: sourceRevision,
		})
	}
	if err != nil {
		return err
	}
	if changed == 0 {
		return revisionConflictAt(run.ID, sourceRevision, previous.Revision)
	}
	run.Revision++
	event, previousPhase := workflowMutationEvent(previous.CurrentPhase, run.CurrentPhase)
	if err := s.transactions.enqueueRunTx(ctx, tx, run, event, previousPhase); err != nil {
		return err
	}
	if err := s.transactions.appendPlannedRowsTx(ctx, tx, run.SessionID, mutation.Messages); err != nil {
		return err
	}
	if strings.TrimSpace(run.EndMessageID) != "" {
		if err := queries.SetWorkflowRunEndMessageID(ctx, db.SetWorkflowRunEndMessageIDParams{
			EndMessageID: db.NullString(run.EndMessageID), ID: run.ID,
		}); err != nil {
			return err
		}
	}
	if mutation.ClearsStartState {
		if err := clearStartState(ctx, queries, run.SessionID, true, true); err != nil {
			return err
		}
	}
	if mutation.Posture != "" {
		if s.transactions.sessions == nil {
			return fmt.Errorf("workflow posture transaction participant unavailable")
		}
		if err := s.transactions.sessions.SetPostureTx(ctx, tx, run.SessionID, mutation.Posture); err != nil {
			return err
		}
	}
	if err := applyWorkerMutation(ctx, queries, run, mutation.Workers); err != nil {
		return err
	}
	if mutation.Workers != (runstate.WorkerMutation{}) || endsPause(previous.Status, run.Status) {
		// Publish worker events in the workflow transaction.
		if err := s.transactions.jobs.EnqueueRunJobEventsTx(ctx, tx, s.transactions.outbox, run.ID); err != nil {
			return err
		}
	}
	if err := insertTeardownTx(ctx, tx, mutation.Teardown); err != nil {
		return err
	}
	response, err := json.Marshal(run)
	if err != nil {
		return err
	}
	rejectionJSON := ""
	if mutation.Rejection != nil {
		rejection, marshalErr := json.Marshal(runstate.CommandRejection{
			Kind: "phase_gate_unmet", Phase: mutation.Rejection.Phase, Reason: mutation.Rejection.Reason,
			FailedGate: mutation.Rejection.FailedGate, Leaves: append([]string(nil), mutation.Rejection.FailedLeaves...),
		})
		if marshalErr != nil {
			return marshalErr
		}
		rejectionJSON = string(rejection)
	}
	return queries.InsertWorkflowCommand(ctx, db.InsertWorkflowCommandParams{
		OperationID: mutation.OperationID, RunID: run.ID, SourceRevision: sourceRevision,
		Kind: mutation.Kind, InputDigest: mutation.InputDigest, ResultRevision: run.Revision,
		ResponseJson: string(response), RejectionJson: rejectionJSON, CommittedAt: timelayout.Format(time.Now().UTC()),
	})
}

// applyWorkerMutation holds, cancels or supersedes the run's workers in the caller's transaction.
func applyWorkerMutation(ctx context.Context, queries *db.Queries, run *api.WorkflowRun, workers runstate.WorkerMutation) error {
	if workers.CancelAll && workers.CancelRunning {
		return fmt.Errorf("workflow worker mutation cannot cancel all and running-only")
	}
	var err error
	if workers.HoldPending {
		if err = queries.SetWorkflowRunHoldsWorkers(ctx, run.ID); err == nil {
			err = queries.HoldWorkflowWorkers(ctx, db.NullString(run.ID))
		}
	}
	if err == nil && workers.CancelRunning {
		err = queries.RequestRunningWorkflowWorkerCancellation(ctx, db.RequestRunningWorkflowWorkerCancellationParams{
			RequestedAt: db.NullString(timelayout.Format(time.Now().UTC())), WorkflowRunID: db.NullString(run.ID),
		})
	}
	if err == nil && workers.CancelAll {
		err = queries.RequestWorkflowWorkerCancellation(ctx, db.RequestWorkflowWorkerCancellationParams{
			RequestedAt: db.NullString(timelayout.Format(time.Now().UTC())), WorkflowRunID: db.NullString(run.ID),
		})
	}
	if phase := strings.TrimSpace(workers.SupersedePhase); err == nil && phase != "" {
		now := timelayout.Format(time.Now().UTC())
		err = queries.SupersedePhaseWorkers(ctx, db.SupersedePhaseWorkersParams{
			ClosedAt:      db.NullString(now),
			ClosedReason:  workerrecords.CloseSuperseded,
			WorkflowRunID: db.NullString(run.ID),
			WorkflowPhase: phase,
		})
		if err == nil {
			err = queries.RequestPhaseWorkerCancellation(ctx, db.RequestPhaseWorkerCancellationParams{
				RequestedAt:   db.NullString(now),
				WorkflowRunID: db.NullString(run.ID),
				WorkflowPhase: phase,
			})
		}
	}
	if err == nil && (workers.CancelRunning || workers.CancelAll) {
		err = recordRunStops(ctx, queries, run)
	}
	return err
}

func (s *Commands) CancelActiveTree(ctx context.Context, target *api.WorkflowRun, exit runstate.TreeExit) ([]api.WorkflowRun, error) {
	if target == nil {
		return nil, fmt.Errorf("target workflow run required")
	}
	payload := runstate.CancelCommandPayload{Reason: exit.Reason, Boundary: true}
	digest, err := runstate.CommandDigest("cancel", payload)
	if err != nil {
		return nil, err
	}
	tx, err := s.transactions.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	runs, err := s.runs.listBySession(ctx, db.New(tx), target.SessionID, 64, api.WorkflowRunStatusActiveValues())
	if err != nil {
		return nil, err
	}
	if runstate.ExpectedRevision(ctx) <= 0 {
		// Without a reviewed revision the cancellation ends the run as it
		// stands now, also after a write since the caller read it.
		for i := range runs {
			if runs[i].ID == target.ID {
				current := runs[i]
				target = &current
			}
		}
	}
	now := time.Now().UTC()
	queries := db.New(tx)
	changed, err := queries.CancelActiveRootWorkflowLineage(ctx, db.CancelActiveRootWorkflowLineageParams{
		Reason: db.NullString(exit.Reason), CompletedAt: db.NullString(timelayout.Format(now)), UpdatedAt: timelayout.Format(now),
		TargetSessionID: target.SessionID, ExpectedID: target.ID, ExpectedRevision: target.Revision,
	})
	if err != nil {
		return nil, err
	}
	if changed == 0 {
		_ = tx.Rollback()
		replayed, ok, replayErr := s.ReplayCommand(ctx, target.ID, target.Revision, "cancel", digest)
		if replayErr != nil {
			return nil, replayErr
		}
		if ok && replayed != nil {
			return []api.WorkflowRun{*replayed}, nil
		}
		return nil, s.transactions.revisionConflict(ctx, target.ID, target.Revision)
	}
	boundaries, err := s.transactions.planCancellationBoundaries(ctx, tx, runs, target.ID, "exited", exit.Reason)
	if err != nil {
		return nil, err
	}
	var canceledTarget api.WorkflowRun
	for i := range runs {
		op, planned := exit.Teardowns[runs[i].ID]
		if err := s.transactions.insertTreeTeardownTx(ctx, tx, &runs[i], op, planned, exit.Reason); err != nil {
			return nil, err
		}
		canceled := runs[i]
		canceled.Status = api.WorkflowRunStatusCanceled
		canceled.PauseReason = exit.Reason
		canceled.CompletedAt = &now
		canceled.UpdatedAt = now
		canceled.Revision++
		if canceled.ID == target.ID {
			canceledTarget = canceled
		}
		if err := s.transactions.enqueueRunTx(ctx, tx, &canceled, api.WorkflowEventKindRunCanceled, ""); err != nil {
			return nil, err
		}
	}
	if err := s.transactions.appendPlannedRowsTx(ctx, tx, target.SessionID, boundaries); err != nil {
		return nil, err
	}
	if exit.ClearsStartState {
		if err := clearStartState(ctx, queries, target.SessionID, true, true); err != nil {
			return nil, err
		}
	}
	if exit.Posture != "" {
		if s.transactions.sessions == nil {
			return nil, fmt.Errorf("workflow posture transaction participant unavailable")
		}
		if err := s.transactions.sessions.SetPostureTx(ctx, tx, target.SessionID, exit.Posture); err != nil {
			return nil, err
		}
	}
	if canceledTarget.ID == "" {
		canceledTarget = *target
		canceledTarget.Status = api.WorkflowRunStatusCanceled
		canceledTarget.PauseReason = exit.Reason
		canceledTarget.CompletedAt = &now
		canceledTarget.UpdatedAt = now
		canceledTarget.Revision++
	}
	response, err := json.Marshal(&canceledTarget)
	if err != nil {
		return nil, err
	}
	if err := queries.InsertWorkflowCommand(ctx, db.InsertWorkflowCommandParams{
		OperationID: runstate.CommandOperationID(ctx, target), RunID: target.ID, SourceRevision: target.Revision,
		Kind: "cancel", InputDigest: digest, ResultRevision: canceledTarget.Revision,
		ResponseJson: string(response), RejectionJson: "", CommittedAt: timelayout.Format(now),
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.transactions.announce()
	return runs, nil
}
