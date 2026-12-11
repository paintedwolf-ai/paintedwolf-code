// Package awaittest provides fixtures for the shipped wait diagnostics.
package awaittest

import (
	"context"
	"log"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/await"
)

type phaseCaptureKey struct{}

type phaseCapture struct {
	observe func(await.PhaseRecord)
}

// CapturePhases delivers log records from the returned operation and its children.
// Use it from serial tests because it temporarily installs a process logger.
func CapturePhases(t testing.TB, observe func(await.PhaseRecord)) context.Context {
	t.Helper()
	previous := slog.Default()
	previousWriter, previousFlags := log.Writer(), log.Flags()
	capture := &phaseCapture{observe: observe}
	// SetDefault connects the standard logger to this handler. Write directly
	// to stderr so delivery cannot re-enter the standard logger.
	handler := slog.NewTextHandler(os.Stderr, nil)
	slog.SetDefault(slog.New(phaseHandler{Handler: handler, capture: capture}))
	t.Cleanup(func() {
		slog.SetDefault(previous)
		log.SetOutput(previousWriter)
		log.SetFlags(previousFlags)
	})
	return context.WithValue(t.Context(), phaseCaptureKey{}, capture)
}

type phaseHandler struct {
	slog.Handler
	capture *phaseCapture
}

func (h phaseHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return (level == slog.LevelDebug && ctx.Value(phaseCaptureKey{}) == h.capture) || h.Handler.Enabled(ctx, level)
}

func (h phaseHandler) Handle(ctx context.Context, record slog.Record) error {
	if record.Message == await.PhaseRecordMessage && ctx.Value(phaseCaptureKey{}) == h.capture {
		fields := make(map[string]slog.Value, record.NumAttrs())
		record.Attrs(func(attr slog.Attr) bool {
			fields[attr.Key] = attr.Value
			return true
		})
		recordedAt, _ := time.Parse(time.RFC3339Nano, fields["recorded_at"].String())
		h.capture.observe(await.PhaseRecord{
			SessionID:  fields["session_id"].String(),
			ToolCallID: fields["tool_call_id"].String(),
			LeaseID:    fields["lease_id"].String(),
			Handle:     fields["handle"].String(),
			Tool:       fields["tool"].String(),
			Phase:      fields["phase"].String(),
			Outcome:    fields["outcome"].String(),
			Status:     fields["status"].String(),
			DurationMS: fields["duration_ms"].Int64(),
			RecordedAt: recordedAt,
			Failed:     fields["failed"].Bool(),
		})
	}
	if h.Handler.Enabled(ctx, record.Level) {
		return h.Handler.Handle(ctx, record)
	}
	return nil
}

func (h phaseHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	h.Handler = h.Handler.WithAttrs(attrs)
	return h
}

func (h phaseHandler) WithGroup(name string) slog.Handler {
	h.Handler = h.Handler.WithGroup(name)
	return h
}
