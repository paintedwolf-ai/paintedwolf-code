package await_test

import (
	"context"
	"log"
	"log/slog"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/await/awaittest"
)

type rawAttrCaptureHandler struct {
	slog.Handler
	records *[]slog.Record
}

func (h rawAttrCaptureHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= slog.LevelDebug
}

func (h rawAttrCaptureHandler) Handle(_ context.Context, rec slog.Record) error {
	*h.records = append(*h.records, rec.Clone())
	return nil
}

func (h rawAttrCaptureHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	h.Handler = h.Handler.WithAttrs(attrs)
	return h
}

func (h rawAttrCaptureHandler) WithGroup(name string) slog.Handler {
	h.Handler = h.Handler.WithGroup(name)
	return h
}

func TestPhaseObserverIsScopedToTheOperation(t *testing.T) {
	var records []await.PhaseRecord
	ctx := awaittest.CapturePhases(t, func(rec await.PhaseRecord) {
		records = append(records, rec)
	})
	await.EmitPhaseRecord(ctx, await.PhaseRecord{
		SessionID:  "s1",
		ToolCallID: "call-1",
		LeaseID:    "lease-1",
		Handle:     "h1",
		Tool:       "wait",
		Phase:      "wait_handler_return",
		Outcome:    "completed",
		Status:     "process_done",
		DurationMS: 4,
		Failed:     true,
	})
	await.EmitPhaseRecord(t.Context(), await.PhaseRecord{Phase: "ignored"})

	if len(records) != 1 || records[0].Handle != "h1" || records[0].RecordedAt.IsZero() {
		t.Fatalf("records = %+v", records)
	}
	if records[0].SessionID != "s1" || records[0].ToolCallID != "call-1" || records[0].LeaseID != "lease-1" ||
		records[0].Tool != "wait" || records[0].Phase != "wait_handler_return" || records[0].Outcome != "completed" ||
		records[0].Status != "process_done" || records[0].DurationMS != 4 || !records[0].Failed {
		t.Fatalf("reconstructed record fields = %+v", records[0])
	}

	// Inspect the actual slog.Record attributes emitted by EmitPhaseRecord so
	// extra attributes (such as command bodies) or duplicate keys cannot hide
	// behind awaittest.CapturePhases reconstruction.
	previous := slog.Default()
	previousWriter, previousFlags := log.Writer(), log.Flags()
	var rawRecords []slog.Record
	slog.SetDefault(slog.New(rawAttrCaptureHandler{
		Handler: slog.NewTextHandler(os.Stderr, nil),
		records: &rawRecords,
	}))
	t.Cleanup(func() {
		slog.SetDefault(previous)
		log.SetOutput(previousWriter)
		log.SetFlags(previousFlags)
	})

	await.EmitPhaseRecord(t.Context(), await.PhaseRecord{
		SessionID:  "s2",
		ToolCallID: "call-2",
		LeaseID:    "lease-2",
		Handle:     "h2",
		Tool:       "wait",
		Phase:      "wait_handler_return",
		Outcome:    "timed_out",
		Status:     "process_running",
		DurationMS: 12,
		Failed:     true,
	})

	if len(rawRecords) != 1 {
		t.Fatalf("raw slog records = %d, want 1", len(rawRecords))
	}
	rec := rawRecords[0]
	if rec.Message != await.PhaseRecordMessage {
		t.Fatalf("message = %q, want %q", rec.Message, await.PhaseRecordMessage)
	}
	gotAttrs := map[string]any{}
	rec.Attrs(func(attr slog.Attr) bool {
		if _, dup := gotAttrs[attr.Key]; dup {
			t.Errorf("duplicate logged attribute %q", attr.Key)
		}
		gotAttrs[attr.Key] = attr.Value.Any()
		return true
	})

	recordedAtRaw, ok := gotAttrs["recorded_at"].(string)
	if !ok {
		t.Fatalf("recorded_at attr = %T (%v), want RFC3339Nano string", gotAttrs["recorded_at"], gotAttrs["recorded_at"])
	}
	if parsed, err := time.Parse(time.RFC3339Nano, recordedAtRaw); err != nil || parsed.IsZero() {
		t.Fatalf("recorded_at = %q, err = %v", recordedAtRaw, err)
	}
	delete(gotAttrs, "recorded_at")

	wantAttrs := map[string]any{
		"session_id":   "s2",
		"tool_call_id": "call-2",
		"lease_id":     "lease-2",
		"handle":       "h2",
		"tool":         "wait",
		"phase":        "wait_handler_return",
		"outcome":      "timed_out",
		"status":       "process_running",
		"duration_ms":  int64(12),
		"failed":       true,
	}
	if !reflect.DeepEqual(gotAttrs, wantAttrs) {
		t.Fatalf("logged attrs = %#v\nwant         = %#v", gotAttrs, wantAttrs)
	}
}
