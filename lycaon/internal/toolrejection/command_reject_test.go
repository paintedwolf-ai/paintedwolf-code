package toolrejection

import (
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// A coordinator read the sandbox refuses carries its rejection code whichever tool attempted it.
func TestCoordinatorReadOutsideScopeIsRejectedForAnyTool(t *testing.T) {
	err := &sandbox.ScopeError{Path: "../elsewhere/notes.txt", Profile: toolcontract.CoordinatorProfileID, Kind: sandbox.ScopeRead}
	for _, tool := range []string{"command", "summarize"} {
		reject := ScopeObservation(toolcontract.CoordinatorProfileID, "", tool, "", err)
		if reject == nil || reject.Code != policycode.CoordinatorReadOutsideScope || reject.Data["path"] != err.Path {
			t.Fatalf("%s: reject = %+v, want COORDINATOR_READ_OUTSIDE_SCOPE for %s", tool, reject, err.Path)
		}
	}
	if reject := ScopeObservation("worker", "", "command", "", err); reject != nil {
		t.Fatalf("non-coordinator profile got %+v, want no coordinator rejection", reject)
	}
}

func TestHTTPBodyRefusalRequiresValidatorProvenance(t *testing.T) {
	const reason = "ordinary argument failure"
	generic := &ToolReject{Code: policycode.ToolArgsInvalid, Data: map[string]any{"reason": reason}}
	if facts, ok := generic.HTTPFacts(); !ok || facts.BodyReason != "" {
		t.Fatal("generic argument validation acquired trusted body text")
	}
	typed := BodyTooLarge(16).Reject("python")
	if facts, ok := typed.HTTPFacts(); !ok || typed.Data["reason"] != facts.BodyReason || facts.BodyReason != "request body exceeds 16 bytes" {
		t.Fatal("typed body constraint lost its sole public reason")
	}
	for _, invalid := range []any{nil, 19, ""} {
		typed.Data["reason"] = invalid
		if facts, ok := typed.HTTPFacts(); !ok || facts.BodyReason != "request body exceeds 16 bytes" {
			t.Fatal("generic feedback details changed the typed body reason")
		}
	}
}

func TestHTTPRefusalFactsComeFromNativeConstructors(t *testing.T) {
	port := RefuseLoopbackPort(4123, "http://localhost")
	port.Data["port"] = uint16(42)
	header := RefuseControlledHeader("Upgrade")
	header.Data["controlled_header"] = "changed"
	pf, ok := port.HTTPFacts()
	hf, valid := header.HTTPFacts()
	if !ok || !valid || pf.Port != 4123 || hf.ControlledHeader != "Upgrade" {
		t.Fatal("public details changed a native refusal fact")
	}
	for _, r := range []*ToolReject{{Code: port.Code, Data: port.Data}, {Code: header.Code, Data: header.Data}} {
		if _, valid := r.HTTPFacts(); valid {
			t.Fatal("generic details supplied native provenance")
		}
	}
}
