package toolrejection

import (
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/linuxsandbox"
	"github.com/lycaon/lycaon/internal/confine/linuxsandbox/linuxsandboxtest"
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

// A confinement refusal names exactly the remedy the platform reported, so
// its guidance can state the step that makes the sandbox available.
func TestConfinementRefusalNamesItsPlatformRemedy(t *testing.T) {
	reasons := []linuxsandbox.Unavailability{{Code: linuxsandbox.UnavailableHelper}}
	for _, remedy := range linuxsandboxtest.Remedies() {
		reasons = append(reasons, linuxsandbox.Unavailability{Code: "reported", Remedy: remedy, Profile: "profile-" + string(remedy)})
	}
	for _, reason := range reasons {
		err := fmt.Errorf("document core: %w", fmt.Errorf("%w: %w", confine.ErrNotConfined, &reason))
		reject := ConfinementFault("command", "editor", err)
		if reject == nil || reject.Code != policycode.ConfinementUnavailable || reject.Data["confinement_remedy"] != string(reason.Remedy) || reject.Data["confinement_profile"] != reason.Profile {
			t.Fatalf("%q: reject = %+v", reason.Remedy, reject)
		}
		for _, remedy := range linuxsandboxtest.Remedies() {
			if named, _ := reject.Data["confinement_remedy_"+string(remedy)].(bool); named != (remedy == reason.Remedy) {
				t.Fatalf("%q refusal names remedy %q = %v", reason.Remedy, remedy, named)
			}
		}
	}
}
