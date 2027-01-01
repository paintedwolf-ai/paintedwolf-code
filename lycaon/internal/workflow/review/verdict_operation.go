package review

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
)

// RecoverVerdictOperations replays pending verdicts; transient failures stay
// pending for the next boot.
func (m *Verdicts) RecoverVerdictOperations(ctx context.Context) error {
	if m == nil || m.Runs == nil {
		return nil
	}
	operations, err := m.Records.PendingVerdictOperations(ctx)
	if err != nil {
		return fmt.Errorf("list pending verdict operations: %w", err)
	}
	return bootrecovery.Each(ctx, "workflow verdict", operations, func(op runstate.VerdictOperation) string { return op.ToolCallID }, m.recoverVerdictOperation)
}

func (m *Verdicts) recoverVerdictOperation(ctx context.Context, op runstate.VerdictOperation) error {
	var input runstate.VerdictSubmission
	if err := json.Unmarshal([]byte(op.EvidenceJSON), &input); err != nil {
		return m.Records.ResolveVerdictOperationDiverged(ctx, op.ToolCallID, "stored verdict input is invalid: "+err.Error())
	}
	_, err := m.RecordReviewLoopVerdict(WithOperationID(ctx, op.ToolCallID), input.SessionID, input.Verdict, input.Cited, input.CitedURLs)
	return err
}
