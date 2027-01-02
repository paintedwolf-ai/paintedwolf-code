package survey

import (
	"context"
	"log/slog"

	"github.com/lycaon/lycaon/internal/curationctx"
)

// Synthesis evidence curate thresholds.
const (
	SynthesisEvidenceBudget      = 24_000
	SynthesisEvidenceMin         = 8_000
	SynthesisCurateBudget        = 15
	SynthesisWorkerReportExcerpt = 1200
	SynthesisTopologyTailBytes   = 4_000
)

// LogSynthesisCurate records one closeout synthesis curation outcome.
func LogSynthesisCurate(ctx context.Context, sessionID string, triggered bool, selected, total int) {
	attrs := []any{
		slog.Bool("synthesis_curate_triggered", triggered),
		slog.Int("synthesis_curate_selected_total", selected),
		slog.String("parent_session_id", sessionID),
	}
	if total > 0 {
		attrs = append(attrs, slog.Int("snapshot_total", total))
	}
	if sess := curationctx.SessionFrom(ctx).SessionID; sess != "" {
		attrs = append(attrs, slog.String("session_id", sess))
	}
	slog.InfoContext(ctx, "synthesis_curate", attrs...)
}
