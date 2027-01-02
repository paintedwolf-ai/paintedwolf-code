package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// settlementNextJobNamespace derives a deterministic UUID for the next job
// admitted when a round settles, so replayed recovery never admits a second.
var settlementNextJobNamespace = uuid.MustParse("c3e9a540-4d1c-4a62-8b3d-2a7e904d6b11")

// NextRoundJobID returns the deterministic job identity for the round admitted
// when settledJobID settles.
func NextRoundJobID(settledJobID string) string {
	return uuid.NewSHA1(settlementNextJobNamespace, []byte("worker-next-round:"+strings.TrimSpace(settledJobID))).String()
}

// SettlementAdmissionRequest carries the facts checked before admitting or
// claiming a settlement-started round.
type SettlementAdmissionRequest struct {
	ParentSessionID string
	ChildSessionID  string
	ProjectID       string
	WorkerID        string
	ScopeMode       string
	WritePaths      []string
	WorkflowRunID   string
}

// SettlementAdmissionCheck evaluates policy gates (spend limit, blueprint
// approval, workflow runnability, write overlap) for a settlement-admitted
// round. A non-empty refusal records next_refused and its structured detail;
// a non-nil error is a storage/infrastructure failure that rolls settlement back.
type SettlementAdmissionCheck func(ctx context.Context, req SettlementAdmissionRequest) (workerstate.NextRefusal, error)

// ClaimRefusalError records a policy refusal evaluated when claiming a
// settlement-admitted round so the stored failure carries the refusal value
// and its structured detail.
type ClaimRefusalError struct {
	Refusal api.WorkerRoundNextRefused
	Detail  workerstate.NextRefusedDetail
}

func (e *ClaimRefusalError) Error() string {
	if e == nil || e.Refusal == "" {
		return "continuation round refused at claim"
	}
	return "continuation round refused at claim: " + string(e.Refusal)
}

// RenderWorkerContinuationEntry renders the host opening entry for a
// settlement-admitted round through the worker-continuation pack template.
func RenderWorkerContinuationEntry(
	ctx context.Context,
	renderer *prompts.InjectRenderer,
	reader prompts.Reader,
	sessionID string,
	startedBy api.WorkerRoundStartedBy,
) (string, error) {
	if renderer == nil {
		return "", fmt.Errorf("inject renderer not configured")
	}
	if startedBy != api.WorkerRoundStartedByContinuation && startedBy != api.WorkerRoundStartedByInstruction {
		return "", fmt.Errorf("invalid settlement started_by %q", startedBy)
	}
	block, err := anchor.RenderInformWithReader(ctx, anchor.InjectWorkerContinuation, anchor.MatchContext{
		Surface:   "worker",
		SessionID: sessionID,
	}, renderer, reader, map[string]any{
		"started_by": string(startedBy),
	})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(block), nil
}

type settlementOutcome struct {
	nextJobID   string
	nextRound   int64
	nextRefused api.WorkerRoundNextRefused
	// coordinatorKnows reports a round the coordinator stopped or redirected
	// itself, with no refused instruction to tell it about.
	coordinatorKnows bool
}

func (s *SQLStore) settleWorkerRoundTx(
	ctx context.Context,
	tx *sql.Tx,
	q *db.Queries,
	jobID string,
	result api.WorkerResult,
	mergeStatus api.WorkerMergeStatus,
	overlayPath, checkpointID, completedAt string,
) (settlementOutcome, error) {
	roundRow, err := q.GetWorkerRoundByJob(ctx, jobID)
	if db.IsNoRows(err) {
		return settlementOutcome{}, nil
	}
	if err != nil {
		return settlementOutcome{}, err
	}
	w, err := q.GetWorker(ctx, roundRow.WorkerID)
	if err != nil {
		return settlementOutcome{}, err
	}
	settledRow, err := q.GetWorkerJob(ctx, jobID)
	if err != nil {
		return settlementOutcome{}, err
	}
	settledTask, err := s.jobs.FromRow(ctx, tx, settledRow)
	if err != nil {
		if settledRow.Status == string(api.WorkerStatusCanceled) {
			readable, damaged, readErr := jobstate.ReadableTask(settledTask, err)
			if readErr != nil {
				return settlementOutcome{}, readErr
			}
			if damaged {
				settledTask = readable
				err = nil
			}
		}
		if err != nil {
			return settlementOutcome{}, err
		}
	}
	if checkpointID != "" {
		if err := s.saveWorkspaceChangesTx(ctx, tx, jobID, settledTask.WorkspaceRoot); err != nil {
			return settlementOutcome{}, err
		}
	}

	legStatus := ""
	if result.CompletionReport != nil {
		legStatus = string(result.CompletionReport.LegStatus)
	}
	changedFiles := mergeStatus == api.WorkerMergeStatusPending
	resultSealed := !changedFiles || checkpointID != "" || overlayPath != ""

	unhandledHandles, err := q.ListWorkerUnhandledResultHandles(ctx, w.ID)
	if err != nil {
		return settlementOutcome{}, err
	}

	stop, err := workerrecords.ReadJobStop(ctx, q, jobID)
	if err != nil {
		return settlementOutcome{}, err
	}

	withdrawal, err := stop.Withdrawal(ctx, q, w, jobID)
	if err != nil {
		return settlementOutcome{}, err
	}
	if withdrawal == nil && stop != nil && stop.ByPerson && roundRow.Ordinal == 1 && settledRow.Attempt == 0 {
		withdrawal = stop.PersonWithdrawal(w)
	}
	var opening workerrecords.OutstandingPage
	var postStopCount int
	if s.records != nil {
		opening, err = s.records.Messages.ListOutstandingWorkerInstructionsTx(ctx, tx, w.ID, workerrecords.MaxFrameInstructions, workerrecords.MaxFrameInstructionBytes)
		if err != nil {
			return settlementOutcome{}, err
		}
		if stop != nil {
			postStop, err := s.records.Messages.ListOutstandingWorkerInstructionsAfterTx(ctx, tx, w.ID, stop.MessageSeq, 1, workerrecords.MaxFrameInstructionBytes)
			if err != nil {
				return settlementOutcome{}, err
			}
			postStopCount = len(postStop.Messages)
		}
	}

	facts := workerstate.SettlementFacts{
		JobCanceled:             settledRow.CancelRequestedAt.Valid || settledRow.Status == string(api.WorkerStatusCanceled) || result.Status == string(api.WorkerStatusCanceled),
		JobFailed:               settledRow.Status == string(api.WorkerStatusFailed) || result.Status == string(api.WorkerSummaryStatusFailed),
		Provenance:              api.WorkerResultProvenance(strings.TrimSpace(string(result.Provenance))),
		LegStatus:               legStatus,
		OutstandingInstructions: len(opening.Messages),
		PostStopInstructions:    postStopCount,
		WorkerClosed:            w.ClosedAt.Valid || withdrawal != nil,
		StopRequested:           stop != nil,
		ChangedFiles:            changedFiles,
		ResultSealed:            resultSealed,
		ResultsAhead:            int(w.ResultsAhead),
		UnhandledResults:        len(unhandledHandles),
	}

	// The next round takes its scope and files from this job.
	if settledTask.WorkspaceKind == api.WorkerWorkspaceKindUnreadable {
		facts.Refusal = api.WorkerRoundNextRefusedInstructionsUnreadable
	}
	var refusalDetail workerstate.NextRefusedDetail
	pre := workerstate.DecideSettlement(facts)
	if pre.AdmitNext && s.settlementCheck != nil {
		scope := settledTask.EffectiveScope()
		refusal, checkErr := s.settlementCheck(ctx, SettlementAdmissionRequest{
			ParentSessionID: settledTask.ParentSessionID,
			ChildSessionID:  settledTask.ChildSessionID,
			ProjectID:       settledTask.ProjectID,
			WorkerID:        w.ID,
			ScopeMode:       string(scope.Mode),
			WritePaths:      append([]string(nil), scope.Paths...),
			WorkflowRunID:   settledTask.WorkflowRunID,
		})
		if checkErr != nil {
			return settlementOutcome{}, checkErr
		}
		facts.Refusal = refusal.Reason
		refusalDetail = refusal.Detail
	}

	decision := workerstate.DecideSettlement(facts)
	if decision.Refused == "" {
		refusalDetail = workerstate.NextRefusedDetail{}
	} else if decision.Refused == api.WorkerRoundNextRefusedResultsWaiting {
		refusalDetail = workerstate.NextRefusedDetail{WaitingHandles: unhandledHandles}
	}
	coordinatorKnows := facts.JobCanceled && stop != nil && stop.ByCoordinator && decision.Refused == ""
	if !decision.AdmitNext || s.records == nil {
		if err := settleRoundRow(ctx, q, db.SettleWorkerRoundByJobParams{
			SettledAt:         db.NullString(completedAt),
			CheckpointID:      checkpointID,
			NextRound:         sql.NullInt64{},
			NextRefused:       string(decision.Refused),
			NextRefusedDetail: refusalDetail.Encode(),
			JobID:             jobID,
		}); err != nil {
			return settlementOutcome{}, err
		}
		if err := withdrawal.Settle(ctx, q, completedAt); err != nil {
			return settlementOutcome{}, err
		}
		if coordinatorKnows {
			if _, err := q.AccountWorkerResultsByJob(ctx, db.AccountWorkerResultsByJobParams{
				OperationID: "settlement:" + jobID + ":stopped", AccountedAt: db.NullString(completedAt), JobID: jobID,
			}); err != nil {
				return settlementOutcome{}, err
			}
		}
		return settlementOutcome{nextRefused: decision.Refused, coordinatorKnows: coordinatorKnows}, nil
	}

	next, err := s.admitContinuationRoundTx(ctx, tx, q, w, roundRow, settledTask, jobID, checkpointID, completedAt, decision.StartedBy)
	next.coordinatorKnows = coordinatorKnows
	return next, err
}

func (s *SQLStore) admitContinuationRoundTx(
	ctx context.Context,
	tx *sql.Tx,
	q *db.Queries,
	w db.Workers,
	roundRow db.WorkerRounds,
	settledTask *api.WorkerTask,
	jobID, checkpointID, completedAt string,
	startedBy api.WorkerRoundStartedBy,
) (settlementOutcome, error) {
	nextJobID := NextRoundJobID(jobID)
	expectedOrdinal := w.NextRoundOrdinal

	if err := settleRoundRow(ctx, q, db.SettleWorkerRoundByJobParams{
		SettledAt:    db.NullString(completedAt),
		CheckpointID: checkpointID,
		NextRound:    sql.NullInt64{Int64: expectedOrdinal, Valid: true},
		NextRefused:  "",
		JobID:        jobID,
	}); err != nil {
		return settlementOutcome{}, err
	}

	nextTask := buildContinuationTask(settledTask, nextJobID)
	if err := insertTask(ctx, tx, q, nextTask, true); err != nil {
		return settlementOutcome{}, err
	}

	hostActor := workerrecords.Actor{
		SessionID:   w.SessionID,
		Role:        workerrecords.RoleHost,
		PrincipalID: "settlement:" + jobID,
	}
	var reviewSubject json.RawMessage
	if strings.TrimSpace(roundRow.ReviewSubjectJson) != "" {
		reviewSubject = json.RawMessage(roundRow.ReviewSubjectJson)
	}
	receipt, err := s.records.AdmitRoundTx(ctx, tx, hostActor, "settlement:"+jobID, w.ID, workerrecords.RoundSpec{
		JobID:           nextJobID,
		StartedBy:       startedBy,
		ExecutionTarget: string(nextTask.ExecutionTarget),
		ReviewSubject:   reviewSubject,
	})
	if err != nil {
		return settlementOutcome{}, err
	}
	if receipt.Ordinal != expectedOrdinal {
		return settlementOutcome{}, fmt.Errorf("settlement next round ordinal %d != expected %d", receipt.Ordinal, expectedOrdinal)
	}
	if err := s.jobs.EnqueueJobEventTx(ctx, tx, s.outbox, nextJobID); err != nil {
		return settlementOutcome{}, err
	}
	return settlementOutcome{nextJobID: nextJobID, nextRound: receipt.Ordinal}, nil
}

// settleRoundRow settles the round that settlement just read in its transaction.
func settleRoundRow(ctx context.Context, q *db.Queries, params db.SettleWorkerRoundByJobParams) error {
	n, err := q.SettleWorkerRoundByJob(ctx, params)
	if err == nil && n != 1 {
		err = fmt.Errorf("round of worker job %s was already settled", params.JobID)
	}
	return err
}

func buildContinuationTask(settled *api.WorkerTask, nextJobID string) api.WorkerTask {
	scope, files := roundFocus(api.TaskScope{Mode: settled.EffectiveScope().Mode}, nil, workerrecords.Worker{}, settled)
	// Only a worker's first round names what the worker starts on.
	scope.BaseOverlayID = ""
	next := api.WorkerTask{
		ID:              nextJobID,
		ProjectID:       settled.ProjectID,
		WorkspaceRootID: settled.WorkspaceRootID,
		WorkspacePath:   settled.WorkspacePath,
		DelegationID:    settled.DelegationID,
		LegID:           settled.LegID,
		ParentSessionID: settled.ParentSessionID,
		ChildSessionID:  settled.ChildSessionID,
		WorkflowRunID:   settled.WorkflowRunID,
		WorkflowPhase:   settled.WorkflowPhase,
		WorkflowWorkID:  settled.WorkflowWorkID,
		ExecutionTarget: settled.ExecutionTarget,
		RunnerID:        settled.RunnerID,
		AgentType:       settled.AgentType,
		Status:          api.WorkerStatusPending,
		Brief:           settled.Brief,
		Files:           files,
		Scope:           &scope,
	}
	if next.EffectiveScope().IsWrite() {
		next.OverlayID = nextJobID
	}
	return next
}
