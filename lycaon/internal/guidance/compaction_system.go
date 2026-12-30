package guidance

import (
	"context"
	"log/slog"

	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/toolreach"
)

const (
	CompactionSessionSummarySystemRef = "compaction/session-summary-system"
	CompactionChunkSummarySystemRef   = "compaction/chunk-summary-system"
	// CompactionContinuationRecordRef renders the record the model reads after
	// compaction: the summarizer's lines plus the host's way back to the rows
	// the summary replaced.
	CompactionContinuationRecordRef = "compaction/continuation-record"
)

// RenderCompactionSystemPrompt renders a lite-model system prompt under guidance/compaction/.
func RenderCompactionSystemPrompt(ctx context.Context, ref string) (string, error) {
	return prompts.RenderUtilityPrompt(ctx, ref, nil)
}

// ContextTrimNotice tells the model that a fit dropped earlier rows, and how the
// request's reader gets one back. A render failure leaves the bare marker.
func ContextTrimNotice(ctx context.Context) string {
	reach := toolreach.FromContext(ctx)
	if !reach.Known() {
		reach = toolreach.Offered(nil)
	}
	text, err := RenderGuidanceWithReach(ctx, reach, "compaction/context-trimmed", nil)
	if err != nil {
		slog.WarnContext(ctx, "context trim notice render", "error", err)
		return hostmarker.ContextTrimmed
	}
	return text
}
