package reporting

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// ProgressHandler returns the row-DML update_progress handler.
func ProgressHandler(store progress.Store, reconciliation progress.TxReconciler) tools.ToolHandler {
	return func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		root := tctx.ChatSessionID()
		if root == "" {
			return "", fmt.Errorf("session required")
		}
		mutation, err := progress.PrepareMutation(args)
		if err != nil {
			var rejected *progress.MutationRejection
			if errors.As(err, &rejected) {
				return "", &toolrejection.ToolReject{Code: rejected.Code, Data: rejected.Data, BeforeEffect: true}
			}
			return "", &toolrejection.ToolReject{
				Code:         policycode.ToolArgsInvalid,
				Data:         map[string]any{"tool": "update_progress", "reason": err.Error()},
				BeforeEffect: true,
			}
		}
		result, err := store.Apply(ctx, root, mutation, progress.ApplyOptions{
			TurnID:      tctx.Turn.UserIntentID,
			ReportTurn:  progress.OnReportTurn(tctx.Turn.TurnSurfaceID),
			PrincipalID: root,
			Reconciler:  reconciliation,
		})
		if err != nil {
			var rejected *progress.MutationRejection
			if errors.As(err, &rejected) {
				if snapshot, ok := rejected.Data["snapshot"].(progress.Snapshot); ok {
					rejected.Data["snapshot"] = progress.ForRequest(root, snapshot)
				}
				return "", &toolrejection.ToolReject{Code: rejected.Code, Data: rejected.Data, BeforeEffect: true}
			}
			return "", err
		}
		if tctx.Effects.Out != nil {
			advanced := result.AdvancesWorkflow()
			tctx.Effects.Out.Facts.WorkflowAdvanced = &advanced
			if len(result.CompletedItemIDs) > 0 {
				tctx.Effects.Out.MarkPlanItemCompleted()
			}
		}
		var sourceArtifact *progress.VerificationArtifact
		if rev, digest := sourceledger.VerificationState(ctx, tctx.Source.Observations, tools.HostWriteRoot(tctx)); rev != "" && digest != "" {
			sourceArtifact = &progress.VerificationArtifact{
				Kind:     progress.VerificationArtifactSourceTree,
				Identity: digest,
				Version:  rev,
			}
		}
		receipt := progress.NewUpdateReceipt(result, sourceArtifact)
		receipt.Message = ProgressReceiptMessage(ctx, receipt)
		raw, _ := literaljson.Marshal(receipt)
		return string(raw), nil
	}
}

// ProgressReceiptMessage writes a receipt's outcome in the pack's words. The
// update is already stored, so a missing text leaves the receipt's fields.
func ProgressReceiptMessage(ctx context.Context, receipt progress.UpdateReceipt) string {
	text, err := guidance.RenderGuidance(ctx, "enrich/progress-receipt", receipt.MessageFacts())
	if err != nil {
		slog.WarnContext(ctx, "progress receipt message", "error", err)
		return ""
	}
	return strings.TrimSpace(text)
}
