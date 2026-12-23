package guidance

import (
	"context"
	"log/slog"
)

// WorkersStoppedWithWorkLeft says that workers whose results were just dealt
// with stopped with work left, and what starts them again. The receipt already
// reports an effect that took place, so copy that cannot render is logged and
// left out of it.
func WorkersStoppedWithWorkLeft(ctx context.Context, workers ...string) string {
	if len(workers) == 0 {
		return ""
	}
	note, err := RenderGuidance(ctx, "enrich/worker-stopped-with-work-left", map[string]any{
		"workers": workers, "several": len(workers) > 1,
	})
	if err != nil {
		slog.WarnContext(ctx, "stopped worker guidance", "error", err)
		return ""
	}
	return note
}
