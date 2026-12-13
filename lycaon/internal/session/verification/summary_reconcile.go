package verification

import (
	"context"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/progress"
)

// TerminalReconciler reads unsettled terminal bound programs and persists
// idempotent verification_settlements rows on reopen/projection without
// re-executing any command.
type TerminalReconciler interface {
	ListUnsettledTerminalObjectives(ctx context.Context, rootSessionID string) ([]invocation.UnsettledTerminalObjective, error)
	RecordVerificationSettlement(ctx context.Context, s invocation.VerificationSettlement) (bool, error)
}

// ReconcileTerminalObjectives durably reconciles any bound program that reached
// a terminal state in invocation_programs without a verification_settlements
// row (for example, after a crash or interrupted write). It never re-executes
// commands and ensures terminal programs never appear as running.
func ReconcileTerminalObjectives(
	ctx context.Context,
	rootSessionID string,
	reconciler TerminalReconciler,
	progressStore progress.Store,
) error {
	if reconciler == nil || strings.TrimSpace(rootSessionID) == "" {
		return nil
	}
	unsettled, err := reconciler.ListUnsettledTerminalObjectives(ctx, rootSessionID)
	if err != nil || len(unsettled) == 0 {
		return err
	}
	var snap progress.Snapshot
	hasSnap := false
	if progressStore != nil {
		if loaded, snapErr := progressStore.Snapshot(ctx, rootSessionID); snapErr == nil {
			snap = loaded
			hasSnap = true
		}
	}
	for _, u := range unsettled {
		b := u.Binding
		occID := "program_settled:" + strings.TrimSpace(b.ProgramID)
		execState := "executed"
		observedVerdict := "unverifiable"
		var exitCode *int
		refusalCode := strings.TrimSpace(u.StopCode)

		switch u.ProgramState {
		case "rejected":
			if u.ExecutedChildNo == 0 {
				occID = "pre_spawn_refusal:" + strings.TrimSpace(b.ToolCallID)
				if occID == "pre_spawn_refusal:" {
					occID = "pre_spawn_refusal:" + strings.TrimSpace(b.ProgramID)
				}
				execState = "unstarted"
				observedVerdict = ""
			} else {
				exitCode = u.StatusCode
				observedVerdict = "unverifiable"
			}
		case "interrupted":
			exitCode = u.StatusCode
			if exitCode == nil {
				execState = "unknown"
			}
			observedVerdict = "unverifiable"
		default:
			exitCode = u.StatusCode
			if exitCode != nil && *exitCode == 0 {
				observedVerdict = "passed"
			} else {
				observedVerdict = "failed"
			}
		}

		objDecision := ""
		if hasSnap {
			for _, row := range snap.Rows {
				if row.ID == b.Objective.ItemID && row.Verification != nil {
					objDecision = row.Verification.Decision.Status
					break
				}
			}
		}
		if execState == "unstarted" && b.RunDisposition == "exact" && progressStore != nil && refusalCode != "" {
			obs := progress.VerificationObservation{
				ReceiptID:   b.ToolCallID,
				Objective:   b.Objective,
				Method:      "child_exit",
				Selector:    b.Objective.Predicate.Selector,
				Executed:    false,
				RefusalCode: refusalCode,
			}
			if obs.ReceiptID == "" {
				obs.ReceiptID = b.ProgramID
			}
			if applied, applyErr := progressStore.Apply(ctx, b.Objective.SessionID, progress.Mutation{}, progress.ApplyOptions{
				CurrentArtifact: progress.VerificationArtifact{Kind: b.Objective.Artifact.Kind},
				Observation:     &obs,
			}); applyErr == nil {
				for _, row := range applied.Snapshot.Rows {
					if row.ID == b.Objective.ItemID && row.Verification != nil {
						objDecision = row.Verification.Decision.Status
						break
					}
				}
			}
		}

		settledAt := u.SettledAt
		if settledAt.IsZero() {
			settledAt = time.Now().UTC()
		}
		if _, err := reconciler.RecordVerificationSettlement(ctx, invocation.VerificationSettlement{
			ProgramID:            b.ProgramID,
			TerminalOccurrenceID: occID,
			SessionID:            b.SessionID,
			RootSessionID:        b.RootSessionID,
			TurnID:               b.Objective.TurnID,
			ObjectiveID:          b.Objective.ItemID,
			ToolCallID:           b.ToolCallID,
			RunDisposition:       b.RunDisposition,
			ExecutionState:       execState,
			ObservedVerdict:      observedVerdict,
			ObjectiveDecision:    objDecision,
			ExitCode:             exitCode,
			Subject:              defaultSummaryScreen(b.Objective.Artifact.Identity),
			DetailRef:            strings.TrimSpace(u.DetailRef),
			RefusalCode:          refusalCode,
			DisplayName:          defaultSummaryScreen(b.DisplayName),
			SettledAt:            settledAt,
		}); err != nil {
			return err
		}
	}
	return nil
}
