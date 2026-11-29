package await

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestPhaseObserverIsScopedToTheOperation(t *testing.T) {
	var records []PhaseRecord
	ctx := WithPhaseObserver(t.Context(), func(rec PhaseRecord) {
		records = append(records, rec)
	})
	fixed := time.Date(2026, 11, 23, 17, 0, 0, 0, time.UTC)

	EmitPhaseRecord(ctx, PhaseRecord{
		SessionID:   "s1",
		ToolCallID:  "call-1",
		Handle:      "h1",
		Tool:        "wait",
		Phase:       "wait_handler_return",
		Status:      "process_done",
		DurationMS:  4,
		ReferenceAt: fixed,
	})
	EmitPhaseRecord(t.Context(), PhaseRecord{Phase: "ignored"})

	if len(records) != 1 || records[0].Handle != "h1" || records[0].RecordedAt.IsZero() {
		t.Fatalf("records = %+v", records)
	}
	raw, err := json.Marshal(records[0])
	if err != nil {
		t.Fatalf("marshal record: %v", err)
	}
	if strings.Contains(string(raw), "echo ") {
		t.Fatalf("record contained command body: %s", string(raw))
	}
}
