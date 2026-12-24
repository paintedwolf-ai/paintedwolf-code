package portablepython

import (
	"context"

	"github.com/lycaon/lycaon/internal/pythondocuments"
)

// FirstStepLedger returns the ledger of the first file change of executionID,
// and saves a settlement with one change when there is none yet.
func FirstStepLedger(ctx context.Context, settlements *SettlementStore, executionID string) (pythondocuments.OperationLedger, error) {
	change := make([]pythondocuments.StagedFileMutation, 1)
	if _, ok, err := settlements.Load(ctx, executionID); err != nil {
		return nil, err
	} else if !ok {
		dec := SettlementDecision{ExecutionID: executionID, Scope: SettlementScope{SessionID: "session"}, Kind: CommitKindFileOnly, Decision: DatabaseOverlayPending}
		if err := settlements.Begin(ctx, dec, change); err != nil {
			return nil, err
		}
	}
	steps, err := settlements.steps(ctx, executionID)
	if err != nil {
		return nil, err
	}
	_, landing := pythondocuments.ExpectRevisions(pythondocuments.NewMemoryDocumentStore(), nil, change, nil).Begin(ctx, change[0])
	return &stepLedger{store: settlements, executionID: executionID, step: &steps[0], landing: landing}, nil
}
