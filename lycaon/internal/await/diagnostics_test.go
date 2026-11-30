package await_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/await/awaittest"
)

func TestPhaseObserverIsScopedToTheOperation(t *testing.T) {
	var records []await.PhaseRecord
	ctx := awaittest.CapturePhases(t, func(rec await.PhaseRecord) {
		records = append(records, rec)
	})
	await.EmitPhaseRecord(ctx, await.PhaseRecord{
		SessionID:  "s1",
		ToolCallID: "call-1",
		Handle:     "h1",
		Tool:       "wait",
		Phase:      "wait_handler_return",
		Status:     "process_done",
		DurationMS: 4,
	})
	await.EmitPhaseRecord(t.Context(), await.PhaseRecord{Phase: "ignored"})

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
