package native

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/toolreach"
)

func addRecallRecoveryAction(ctx context.Context, result *recall.Result) {
	ref := ""
	switch {
	case result.History != nil && len(result.History.Entries) == 0 && result.History.Format != "" && result.Resolution == recall.ResolutionNoMatchInScope:
		ref = "recall/body-missing"
	case result.NextRequest != nil:
		ref = "recall/history-continuation"
	case result.History != nil && result.History.Format == "index" && len(result.History.Entries) > 0:
		ref = "recall/record-request"
	default:
		for _, hit := range result.Hits {
			if hit.Record != nil {
				ref = "recall/record-request"
				break
			}
		}
	}
	if ref == "" {
		return
	}
	reach := toolreach.FromContext(ctx)
	if !reach.Known() {
		reach = toolreach.Offered(nil)
	}
	if action, err := guidance.RenderGuidanceWithReach(ctx, reach, ref, nil); err == nil {
		result.NextAction = strings.TrimSpace(result.NextAction + "\n" + action)
	}
}

func recallCoordinateRejectFacts(err *recall.ErrHistoryCoordinates) map[string]any {
	facts := map[string]any{"field": err.Field, "reason": err.Reason}
	switch err.Defect {
	case recall.HistoryDefectMode:
		facts["recall_history_mode_invalid"] = true
	case recall.HistoryDefectBounds:
		facts["recall_history_bounds_invalid"] = true
	case recall.HistoryDefectBody:
		facts["recall_history_body_missing"] = true
	case recall.HistoryDefectSearch:
		facts["recall_history_search_invalid"] = true
	case recall.HistoryDefectNone:
	}
	return facts
}
