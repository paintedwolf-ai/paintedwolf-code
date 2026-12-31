package toolfeedback

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBlockedLandingOffersRecoveryWithoutDiscard(t *testing.T) {
	bp := stockBlockPlane(t)
	offered := []string{"preview_overlay", "promote_overlay", "ask_user", "reject_overlay", "task"}
	ctx := toolreach.WithRequest(t.Context(), toolreach.Offered(offered))
	code := policycode.OverlayPromoteBlocked
	for _, reason := range []string{"transaction_unfinished", "unknown_spelling", "git_boundary"} {
		t.Run(reason, func(t *testing.T) {
			err := bp.RejectObservation(ctx, "promote_overlay", "fixture", nil, &toolrejection.ToolReject{
				Code: code, Data: map[string]any{"reason": reason, "overlay_id": "result-1", "worker": "editor"},
			})
			ref, ok := guidance.RefusalFromError(err)
			if !ok || ref.Code() != code || ref.Code().UIVisibility() != api.ToolResultUiVisibilityNormal {
				t.Fatalf("missing visible landing refusal: %v", err)
			}
			calls, _ := ref.Facts.FeedbackFor(code).Details[api.ToolFeedbackNextCalls].([]toolreach.Call)
			if strings.Contains(err.Error(), reason) {
				t.Fatalf("refusal leaked raw reason token %q: %v", reason, err)
			}
			if len(calls) == 0 {
				t.Fatal("no recovery offered")
			}
			for _, call := range calls {
				switch call.Tool {
				case "preview_overlay", "promote_overlay", "ask_user":
				default:
					t.Errorf("unsafe action for a kept result: %+v", call)
				}
			}
		})
	}
}
