package toolrejection

import (
	"testing"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// A coordinator read the sandbox refuses carries its rejection code whichever tool attempted it.
func TestCoordinatorReadOutsideScopeIsRejectedForAnyTool(t *testing.T) {
	err := &sandbox.ScopeError{Path: "../elsewhere/notes.txt", Profile: toolcontract.CoordinatorProfileID, Kind: sandbox.ScopeRead}
	for _, tool := range []string{"command", "summarize"} {
		reject := ScopeObservation(toolcontract.CoordinatorProfileID, "", tool, "", err)
		if reject == nil || reject.Code != "COORDINATOR_READ_OUTSIDE_SCOPE" || reject.Data["path"] != err.Path {
			t.Fatalf("%s: reject = %+v, want COORDINATOR_READ_OUTSIDE_SCOPE for %s", tool, reject, err.Path)
		}
	}
	if reject := ScopeObservation("worker", "", "command", "", err); reject != nil {
		t.Fatalf("non-coordinator profile got %+v, want no coordinator rejection", reject)
	}
}

func TestHTTPBodyRefusalRequiresValidatorProvenance(t *testing.T) {
	const reason = "ordinary argument failure"
	generic := &ToolReject{Code: "TOOL_ARGS_INVALID", Data: map[string]any{"reason": reason}}
	if facts, ok := generic.HTTPFacts(); !ok || facts.BodyReason != "" {
		t.Fatal("generic argument validation acquired trusted body text")
	}
	typed := BodyTooLarge(16).Reject("python")
	if facts, ok := typed.HTTPFacts(); !ok || typed.Data["reason"] != facts.BodyReason || facts.BodyReason != "request body exceeds 16 bytes" {
		t.Fatal("typed body constraint lost its sole public reason")
	}
	for _, invalid := range []any{nil, 19, ""} {
		typed.Data["reason"] = invalid
		if _, ok := typed.HTTPFacts(); ok {
			t.Fatal("malformed trusted body reason was admitted")
		}
	}
}
