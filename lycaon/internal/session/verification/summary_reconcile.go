package verification

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/pkg/api"
)

// TerminalReconciler reads unsettled terminal bound programs and persists
// provisional verification_settlements rows on reopen/projection without
// re-executing any command. An authoritative settlement later supersedes any
// provisional "reconciled:" row for the same program.
type TerminalReconciler interface {
	ListUnsettledTerminalObjectives(ctx context.Context, rootSessionID string) ([]invocation.UnsettledTerminalObjective, error)
	RecordVerificationSettlement(ctx context.Context, s invocation.VerificationSettlement) (bool, error)
}

// ReconcileTerminalObjectives durably reconciles any bound program that reached
// a terminal state in invocation_programs without a verification_settlements
// row (for example, after a crash or during an interleaving gap). It writes a
// provisional "reconciled:" row that never invents "passed" on exit 0, never
// copies an unrelated attempt's objective_decision, and is cleanly replaced if
// authoritative settlement runs afterward.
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
		// Provisional key so authoritative settlement ("program_settled:<id>")
		// replaces this row cleanly if it runs after an interleaving gap.
		occID := "reconciled:" + strings.TrimSpace(b.ProgramID)
		execState := api.VerificationExecutionStateExecuted
		var observedVerdict api.VerificationObservedVerdict
		var exitCode *int
		refusalCode := strings.TrimSpace(u.StopCode)

		switch u.ProgramState {
		case db.InvocationProgramStateRejected:
			if u.ExecutedChildNo == 0 {
				execState = api.VerificationExecutionStateUnstarted
				observedVerdict = ""
			} else {
				exitCode = u.StatusCode
				observedVerdict = api.VerificationObservedVerdictUnverifiable
			}
		case db.InvocationProgramStateInterrupted:
			exitCode = u.StatusCode
			if exitCode == nil {
				execState = api.VerificationExecutionStateUnknown
			}
			observedVerdict = api.VerificationObservedVerdictUnverifiable
		case db.InvocationProgramStateRunning,
			db.InvocationProgramStateWaiting,
			db.InvocationProgramStateCompleted,
			db.InvocationProgramStateFailed:
			exitCode, observedVerdict = reconcileUnsettledExitVerdict(u.StatusCode)
		default:
			exitCode, observedVerdict = reconcileUnsettledExitVerdict(u.StatusCode)
		}

		// Never copy an unrelated attempt's objective_decision: only carry
		// a decision if progress already recorded this exact child receipt.
		var objDecision api.VerificationDecision
		if hasSnap && u.ChildReceiptID != "" {
			for _, row := range snap.Rows {
				if row.ID == b.Objective.ItemID && row.Verification != nil && row.Verification.Decision.ReceiptID == u.ChildReceiptID {
					objDecision = row.Verification.Decision.Status
					break
				}
			}
		}
		if execState == api.VerificationExecutionStateUnstarted && b.RunDisposition == api.VerificationRunDispositionExact && progressStore != nil && refusalCode != "" {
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
			applied, applyErr := progressStore.Apply(ctx, b.Objective.SessionID, progress.Mutation{}, progress.ApplyOptions{
				CurrentArtifact: progress.VerificationArtifact{Kind: b.Objective.Artifact.Kind},
				Observation:     &obs,
			})
			if applyErr != nil {
				if !errors.Is(applyErr, progress.ErrVerificationItemUnavailable) {
					return applyErr
				}
			} else {
				for _, row := range applied.Snapshot.Rows {
					if row.ID == b.Objective.ItemID && row.Verification != nil && row.Verification.Decision.ReceiptID == obs.ReceiptID {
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
			ChildReceiptID:       u.ChildReceiptID,
			RunDisposition:       b.RunDisposition,
			ExecutionState:       execState,
			ObservedVerdict:      observedVerdict,
			ObjectiveDecision:    objDecision,
			ExitCode:             exitCode,
			Subject:              defaultSummaryScreenWithContext(ctx, b.Objective.Artifact.Identity),
			DetailRef:            strings.TrimSpace(u.DetailRef),
			RefusalCode:          refusalCode,
			DisplayName:          defaultSummaryScreenWithContext(ctx, b.DisplayName),
			SettledAt:            settledAt,
		}); err != nil {
			return err
		}
	}
	return nil
}

// reconcileUnsettledExitVerdict derives the provisional verdict for an unsettled
// command program: nonzero exit is failed, while exit 0 stays unverifiable until
// authoritative settlement evaluates source identity and predicate checks.
func reconcileUnsettledExitVerdict(statusCode *int) (*int, api.VerificationObservedVerdict) {
	if statusCode != nil && *statusCode != 0 {
		return statusCode, api.VerificationObservedVerdictFailed
	}
	return statusCode, api.VerificationObservedVerdictUnverifiable
}
