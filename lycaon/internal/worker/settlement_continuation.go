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
// round. A non-empty refusal records next_refused; a non-nil error is a
// storage/infrastructure failure that rolls settlement back.
type SettlementAdmissionCheck func(ctx context.Context, req SettlementAdmissionRequest) (api.WorkerRoundNextRefused, error)

// ClaimRefusalError records a policy refusal evaluated when claiming a
// settlement-admitted round so the stored failure carries the refusal value.
type ClaimRefusalError struct {
	Refusal api.WorkerRoundNextRefused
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
}

// settledRound is a round settled in the running transaction, with what the
// round that follows it needs. A nil next admits none.
type settledRound struct {
	refused api.WorkerRoundNextRefused
	next    *nextRound
}

type nextRound struct {
	worker        db.Workers
	settled       *api.WorkerTask
	startedBy     api.WorkerRoundStartedBy
	reviewSubject string
	ordinal       int64
}

// settleWorkerRoundTx records that jobID's round ended and what follows it.
// admitNextRoundTx then starts the round that follows, once the events of the
// settled one are written: a round starts after the one before it ended.
func (s *SQLStore) settleWorkerRoundTx(
	ctx context.Context,
	tx *sql.Tx,
	q *db.Queries,
	jobID string,
	result api.WorkerResult,
	mergeStatus api.WorkerMergeStatus,
	overlayPath, checkpointID, completedAt string,
) (settledRound, error) {
	roundRow, err := q.GetWorkerRoundByJob(ctx, jobID)
	if db.IsNoRows(err) {
		return settledRound{}, nil
	}
	if err != nil {
		return settledRound{}, err
	}
	w, err := q.GetWorker(ctx, roundRow.WorkerID)
	if err != nil {
		return settledRound{}, err
	}
	settledRow, err := q.GetWorkerJob(ctx, jobID)
	if err != nil {
		return settledRound{}, err
	}
	settledTask, err := s.jobs.FromRow(ctx, tx, settledRow)
	if err != nil {
		return settledRound{}, err
	}

	legStatus := ""
	if result.CompletionReport != nil {
		legStatus = string(result.CompletionReport.LegStatus)
	}
	changedFiles := mergeStatus == api.WorkerMergeStatusPending
	resultSealed := !changedFiles || checkpointID != "" || overlayPath != ""

	unhandled, err := q.CountWorkerUnhandledResults(ctx, w.ID)
	if err != nil {
		return settledRound{}, err
	}

	var opening workerrecords.OutstandingPage
	var postStopCount int
	if s.records != nil {
		opening, err = s.records.Messages.ListOutstandingWorkerInstructionsTx(ctx, tx, w.ID, workerrecords.MaxFrameInstructions, workerrecords.MaxFrameInstructionBytes)
		if err != nil {
			return settledRound{}, err
		}
		if w.StopRequestedAt.Valid && w.StopRequestedSeq.Valid {
			postStop, err := s.records.Messages.ListOutstandingWorkerInstructionsAfterTx(ctx, tx, w.ID, w.StopRequestedSeq.Int64, 1, workerrecords.MaxFrameInstructionBytes)
			if err != nil {
				return settledRound{}, err
			}
			postStopCount = len(postStop.Messages)
		}
	}

	facts := workerstate.SettlementFacts{
		JobCanceled:             settledRow.CancelRequestedAt.Valid || settledRow.Status == string(api.WorkerStatusCanceled) || result.Status == string(api.WorkerStatusCanceled),
		JobFailed:               result.Status == string(api.WorkerSummaryStatusFailed),
		Provenance:              api.WorkerResultProvenance(strings.TrimSpace(string(result.Provenance))),
		LegStatus:               legStatus,
		OutstandingInstructions: len(opening.Messages),
		PostStopInstructions:    postStopCount,
		WorkerClosed:            w.ClosedAt.Valid,
		StopRequested:           w.StopRequestedAt.Valid,
		ChangedFiles:            changedFiles,
		ResultSealed:            resultSealed,
		ResultsAhead:            int(w.ResultsAhead),
		UnhandledResults:        int(unhandled),
	}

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
			return settledRound{}, checkErr
		}
		facts.Refusal = refusal
	}

	decision := workerstate.DecideSettlement(facts)
	if !decision.AdmitNext || s.records == nil {
		if _, err := q.SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{
			SettledAt:    db.NullString(completedAt),
			CheckpointID: checkpointID,
			NextRound:    sql.NullInt64{},
			NextRefused:  string(decision.Refused),
			JobID:        jobID,
		}); err != nil {
			return settledRound{}, err
		}
		// The coordinator knows how a round it stopped itself ended. A refused
		// instruction is news to it.
		if facts.JobCanceled && w.StoppedByCoordinator != 0 && decision.Refused == "" {
			if _, err := q.AccountWorkerResultsByJob(ctx, db.AccountWorkerResultsByJobParams{
				OperationID: "settlement:" + jobID + ":stopped", AccountedAt: db.NullString(completedAt), JobID: jobID,
			}); err != nil {
				return settledRound{}, err
			}
		}
		return settledRound{refused: decision.Refused}, nil
	}

	next := &nextRound{
		worker: w, settled: settledTask, startedBy: decision.StartedBy,
		reviewSubject: strings.TrimSpace(roundRow.ReviewSubjectJson), ordinal: w.NextRoundOrdinal,
	}
	if _, err := q.SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{
		SettledAt:    db.NullString(completedAt),
		CheckpointID: checkpointID,
		NextRound:    sql.NullInt64{Int64: next.ordinal, Valid: true},
		NextRefused:  "",
		JobID:        jobID,
	}); err != nil {
		return settledRound{}, err
	}
	return settledRound{next: next}, nil
}

// admitNextRoundTx starts the round that follows a settled one, when one does.
func (s *SQLStore) admitNextRoundTx(ctx context.Context, tx *sql.Tx, q *db.Queries, round settledRound) (settlementOutcome, error) {
	next := round.next
	if next == nil {
		return settlementOutcome{nextRefused: round.refused}, nil
	}
	settledJobID := next.settled.ID
	nextJobID := NextRoundJobID(settledJobID)
	nextTask := buildContinuationTask(next.settled, nextJobID)
	if err := insertTask(ctx, tx, q, nextTask, true); err != nil {
		return settlementOutcome{}, err
	}

	hostActor := workerrecords.Actor{
		SessionID:   next.worker.SessionID,
		Role:        workerrecords.RoleHost,
		PrincipalID: "settlement:" + settledJobID,
	}
	var reviewSubject json.RawMessage
	if next.reviewSubject != "" {
		reviewSubject = json.RawMessage(next.reviewSubject)
	}
	receipt, err := s.records.AdmitRoundTx(ctx, tx, hostActor, "settlement:"+settledJobID, next.worker.ID, workerrecords.RoundSpec{
		JobID:           nextJobID,
		StartedBy:       next.startedBy,
		ExecutionTarget: string(nextTask.ExecutionTarget),
		ReviewSubject:   reviewSubject,
	})
	if err != nil {
		return settlementOutcome{}, err
	}
	if receipt.Ordinal != next.ordinal {
		return settlementOutcome{}, fmt.Errorf("settlement next round ordinal %d != expected %d", receipt.Ordinal, next.ordinal)
	}
	if err := s.jobs.EnqueueJobEventTx(ctx, tx, s.outbox, nextJobID); err != nil {
		return settlementOutcome{}, err
	}
	return settlementOutcome{nextJobID: nextJobID, nextRound: receipt.Ordinal}, nil
}

func buildContinuationTask(settled *api.WorkerTask, nextJobID string) api.WorkerTask {
	var scopeCopy *api.TaskScope
	if settled.Scope != nil {
		cp := *settled.Scope
		cp.Paths = append([]string(nil), settled.Scope.Paths...)
		// Only a worker's first round names what the worker starts on.
		cp.BaseOverlayID = ""
		scopeCopy = &cp
	}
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
		Files:           append([]string(nil), settled.Files...),
		Scope:           scopeCopy,
	}
	if next.EffectiveScope().IsWrite() {
		next.OverlayID = nextJobID
	}
	return next
}
