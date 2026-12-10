package await

import (
	"context"
	"log/slog"
	"time"
)

// PhaseRecord captures value-free timing and correlation facts across wait admission,
// process report publication, exact-handle evaluation, and transcript delivery.
type PhaseRecord struct {
	SessionID  string
	ToolCallID string
	LeaseID    string
	Handle     string
	Tool       string
	Phase      string
	Outcome    string
	Status     string
	DurationMS int64
	RecordedAt time.Time
	Failed     bool
}

// PhaseRecordMessage is the log message every phase record is written under.
const PhaseRecordMessage = "wait delivery phase"

// EmitPhaseRecord logs a value-free debug record.
func EmitPhaseRecord(ctx context.Context, rec PhaseRecord) {
	if rec.RecordedAt.IsZero() {
		rec.RecordedAt = time.Now().UTC()
	}
	slog.DebugContext(ctx, PhaseRecordMessage,
		"session_id", rec.SessionID,
		"tool_call_id", rec.ToolCallID,
		"lease_id", rec.LeaseID,
		"handle", rec.Handle,
		"tool", rec.Tool,
		"phase", rec.Phase,
		"outcome", rec.Outcome,
		"status", rec.Status,
		"duration_ms", rec.DurationMS,
		"recorded_at", rec.RecordedAt.UTC().Format(time.RFC3339Nano),
		"failed", rec.Failed,
	)
}
