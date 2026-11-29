package await

import (
	"context"
	"log/slog"
	"time"
)

// PhaseRecord captures value-free timing and correlation facts across wait admission,
// process report publication, exact-handle evaluation, and transcript delivery.
type PhaseRecord struct {
	SessionID   string
	ToolCallID  string
	LeaseID     string
	Handle      string
	Tool        string
	Phase       string
	Outcome     string
	Status      string
	DurationMS  int64
	RecordedAt  time.Time
	ReferenceAt time.Time
	Failed      bool
}

type phaseObserverKey struct{}

// WithPhaseObserver attaches a phase sink to the operation and its children.
func WithPhaseObserver(ctx context.Context, observe func(PhaseRecord)) context.Context {
	if observe == nil {
		return ctx
	}
	return context.WithValue(ctx, phaseObserverKey{}, observe)
}

// EmitPhaseRecord logs a value-free debug record and notifies the operation's sink.
func EmitPhaseRecord(ctx context.Context, rec PhaseRecord) {
	if rec.RecordedAt.IsZero() {
		rec.RecordedAt = time.Now().UTC()
	}
	slog.DebugContext(ctx, "wait delivery phase",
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
	if observe, _ := ctx.Value(phaseObserverKey{}).(func(PhaseRecord)); observe != nil {
		observe(rec)
	}
}
