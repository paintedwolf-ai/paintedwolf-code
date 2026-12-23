package portablepython

import (
	"context"

	"github.com/lycaon/lycaon/internal/pythondocuments"
)

// FirstStepLedger returns the ledger of the first file change of executionID,
// and saves a settlement with one change when there is none yet.
func FirstStepLedger(ctx context.Context, settlements *SettlementStore, executionID string) (pythondocuments.OperationLedger, error) {
	if _, ok, err := settlements.Load(ctx, executionID); err != nil {
		return nil, err
	} else if !ok {
		dec := SettlementDecision{ExecutionID: executionID, Scope: SettlementScope{SessionID: "session"}, Kind: CommitKindFileOnly, Decision: DatabaseOverlayPending}
		if err := settlements.Begin(ctx, dec, make([]pythondocuments.StagedFileMutation, 1)); err != nil {
			return nil, err
		}
	}
	steps, err := settlements.steps(ctx, executionID)
	if err != nil {
		return nil, err
	}
	return &stepLedger{store: settlements, executionID: executionID, step: &steps[0], landing: &pythondocuments.Landing{}}, nil
}
