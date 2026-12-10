package hitl

import (
	"database/sql"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Guidance and the gated call are read from the one place each checkpoint
// kind records them, whatever else the row carries.
func TestCheckpointReadsFollowTheKind(t *testing.T) {
	for _, kind := range append(api.AllCheckpointKindValues(), "unknown") {
		for _, withResult := range []bool{false, true} {
			for _, withContent := range []bool{false, true} {
				for _, withPayloadCall := range []bool{false, true} {
					row := StoredCheckpoint{Kind: kind, Payload: map[string]any{}, Args: map[string]any{"tool_call_id": "from-args"}}
					if withResult {
						row.Result = &DecisionResult{Comments: "tool guidance"}
					}
					if withContent {
						row.ContentResult = &ContentApplyResolve{Guidance: "content guidance"}
					}
					if withPayloadCall {
						row.Payload["tool_call_id"] = "call-1"
					}
					wantGuidance, wantCall := "", ""
					switch kind {
					case api.CheckpointKindToolApproval:
						if withResult {
							wantGuidance = "tool guidance"
						}
						if withPayloadCall {
							wantCall = "call-1"
						}
					case api.CheckpointKindContentApply:
						if withContent {
							wantGuidance = "content guidance"
						}
					}
					if got := rejectionGuidance(row); got != wantGuidance {
						t.Fatalf("kind %q result=%v content=%v: guidance %q, want %q", kind, withResult, withContent, got, wantGuidance)
					}
					if got := checkpointToolCallID(row); got != wantCall {
						t.Fatalf("kind %q payload call=%v: call %q, want %q", kind, withPayloadCall, got, wantCall)
					}
				}
			}
		}
	}
}

// Every resolution round-trips through the one stored shape; any other shape
// is refused rather than guessed.
func TestCheckpointResultStoredShape(t *testing.T) {
	results := []*DecisionResult{nil, {Approved: true, Comments: "ok"}}
	contents := []*ContentApplyResolve{nil, {Guidance: "edit"}}
	for _, result := range results {
		for _, content := range contents {
			stored, err := checkpointResultJSON(result, content)
			testutil.FailErr(t, "checkpointResultJSON failed", err)
			gotResult, gotContent, err := decodeCheckpointResult(stored)
			if err != nil || (gotResult == nil) != (result == nil) || (gotContent == nil) != (content == nil) {
				t.Fatalf("round trip %v/%v: %v/%v %v", result, content, gotResult, gotContent, err)
			}
		}
	}
	for _, shape := range []string{`{"approved":true,"comments":"bare"}`, `[]`, `"tool"`} {
		if _, _, err := decodeCheckpointResult(sql.NullString{String: shape, Valid: true}); err == nil {
			t.Fatalf("shape %s was read", shape)
		}
	}
}
