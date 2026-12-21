package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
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
type SettlementAdmissionCheck func(ctx context.Context, req SettlementAdmissionRequest) (workerstate.NextRefusal, error)

// FormatContinuationEntry builds the typed host continuation entry stored once
// on a continuation job. It carries the standing brief, the delivered result
// handle, any opening instructions, and states that the previous round's
// background processes have ended.
func FormatContinuationEntry(brief, deliveredResultID string, openingInstructions []string) string {
	var b strings.Builder
	b.WriteString("Continuation round opened by the host.\n")
	if brief = strings.TrimSpace(brief); brief != "" {
		b.WriteString("Standing brief: ")
		b.WriteString(brief)
		b.WriteString("\n")
	}
	if deliveredResultID = strings.TrimSpace(deliveredResultID); deliveredResultID != "" {
		b.WriteString("Delivered result: ")
		b.WriteString(deliveredResultID)
		b.WriteString("\n")
	}
	b.WriteString("Runtime: background processes from the previous round have ended.\n")
	if len(openingInstructions) > 0 {
		b.WriteString("Opening instructions:\n")
		for _, inst := range openingInstructions {
			inst = strings.TrimSpace(inst)
			if inst == "" {
				continue
			}
			b.WriteString("- ")
			b.WriteString(inst)
			b.WriteString("\n")
		}
	}
	return strings.TrimSpace(b.String())
}

type settlementOutcome struct {
	nextJobID   string
	nextRound   int64
	nextRefused workerstate.NextRefusal
}

func (s *SQLStore) settleWorkerRoundTx(
	ctx context.Context,
	tx *sql.Tx,
	q *db.Queries,
	jobID, resultID string,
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
		return settlementOutcome{}, err
	}

	legStatus := ""
	if result.CompletionReport != nil {
		legStatus = strings.TrimSpace(result.CompletionReport.LegStatus)
	}
	changedFiles := mergeStatus == api.WorkerMergeStatusPending
	resultSealed := !changedFiles || checkpointID != "" || overlayPath != ""

	facts := workerstate.SettlementFacts{
		JobCanceled:             settledRow.CancelRequestedAt.Valid || result.Status == string(api.WorkerStatusCanceled),
		JobFailed:               result.Status == string(api.WorkerSummaryStatusFailed),
		Provenance:              strings.TrimSpace(result.Provenance),
		LegStatus:               legStatus,
		OutstandingInstructions: 0,
		WorkerClosed:            w.ClosedAt.Valid,
		ChangedFiles:            changedFiles,
		ResultSealed:            resultSealed,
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
			return settlementOutcome{}, checkErr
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
			return settlementOutcome{}, err
		}
		return settlementOutcome{nextRefused: decision.Refused}, nil
	}

	nextJobID := NextRoundJobID(jobID)
	expectedOrdinal := w.NextRoundOrdinal

	if _, err := q.SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{
		SettledAt:    db.NullString(completedAt),
		CheckpointID: checkpointID,
		NextRound:    sql.NullInt64{Int64: expectedOrdinal, Valid: true},
		NextRefused:  "",
		JobID:        jobID,
	}); err != nil {
		return settlementOutcome{}, err
	}

	nextTask := buildContinuationTask(settledTask, nextJobID, resultID)
	if err := insertTask(ctx, q, nextTask); err != nil {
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
	target := string(nextTask.ExecutionTarget)
	if target == "" {
		target = roundRow.ExecutionTarget
	}
	receipt, err := s.records.AdmitRoundTx(ctx, tx, hostActor, "settlement:"+jobID, w.ID, workerrecords.RoundSpec{
		JobID:           nextJobID,
		StartedBy:       workerrecords.RoundStartedBy(decision.StartedBy),
		ExecutionTarget: target,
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

func buildContinuationTask(settled *api.WorkerTask, nextJobID, deliveredResultID string) api.WorkerTask {
	var scopeCopy *api.TaskScope
	if settled.Scope != nil {
		cp := *settled.Scope
		cp.Paths = append([]string(nil), settled.Scope.Paths...)
		scopeCopy = &cp
	}
	target := settled.ExecutionTarget
	if target == "" {
		target = api.ExecutionTargetLocal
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
		ExecutionTarget: target,
		RunnerID:        settled.RunnerID,
		AgentType:       settled.AgentType,
		Status:          api.WorkerStatusPending,
		SpawnReason:     api.SpawnReasonContinuation,
		Brief:           settled.Brief,
		Prompt:          FormatContinuationEntry(settled.Brief, deliveredResultID, nil),
		Files:           append([]string(nil), settled.Files...),
		Scope:           scopeCopy,
	}
	if next.EffectiveScope().IsWrite() {
		next.OverlayID = nextJobID
	}
	return next
}
