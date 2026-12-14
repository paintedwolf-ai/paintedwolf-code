package hitl

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestExecutionCapabilitySpecsAndElevatedEffects(t *testing.T) {
	caps := AllExecutionCapabilities()
	if len(caps) == 0 {
		t.Fatal("AllExecutionCapabilities returned empty slice")
	}
	for _, capName := range caps {
		spec, ok := ExecutionCapabilitySpecFor(string(capName))
		if !ok || spec.Capability != capName {
			t.Fatalf("ExecutionCapabilitySpecFor(%q) = (%+v, %v)", capName, spec, ok)
		}
		if got := ExecutionCapabilityCoverage(string(capName)); got == "" || got != spec.Coverage {
			t.Errorf("%q coverage = %q, want %q", capName, got, spec.Coverage)
		}
		grant := ApprovalGrant{
			Predicate: ApprovalGrantPredicate{
				Category: ApprovalGrantCategoryExecutionCapability,
				Pattern:  string(capName),
			},
		}
		gotEffects := ElevatedGrantEffects(grant)
		if spec.ElevatedEffect != "" {
			if !slices.Equal(gotEffects, []api.ElevatedAccessEffect{spec.ElevatedEffect}) {
				t.Errorf("%q ElevatedGrantEffects = %v, want [%s]", capName, gotEffects, spec.ElevatedEffect)
			}
		} else if len(gotEffects) != 0 {
			t.Errorf("%q ElevatedGrantEffects = %v, want empty", capName, gotEffects)
		}
	}
	if got := ExecutionCapabilityCoverage("unknown_capability"); got != "" {
		t.Errorf("unknown capability coverage = %q, want empty", got)
	}
}

func TestApprovalGrantCategorySpecsComplete(t *testing.T) {
	categories := AllApprovalGrantCategories()
	if len(categories) == 0 {
		t.Fatal("AllApprovalGrantCategories returned empty slice")
	}
	// Returned slice must be a defensive copy.
	first := categories[0]
	categories[0] = "mutated"
	if got := AllApprovalGrantCategories()[0]; got != first {
		t.Fatalf("AllApprovalGrantCategories returned aliased slice: got %q, want %q", got, first)
	}

	for _, cat := range AllApprovalGrantCategories() {
		spec, ok := ApprovalGrantCategorySpecFor(cat)
		if !ok || spec.Category != cat {
			t.Fatalf("ApprovalGrantCategorySpecFor(%q) = (%+v, %v)", cat, spec, ok)
		}
		if spec.InternalOnly {
			if spec.DeviceRungAllowed {
				t.Errorf("internal-only category %q must not allow device rung", cat)
			}
		} else if spec.WireCategory != api.ApprovalGrantCategory(cat) {
			t.Errorf("public category %q WireCategory = %q, want %q", cat, spec.WireCategory, cat)
		}
		grant := ApprovalGrant{Predicate: ApprovalGrantPredicate{Category: cat}}
		gotEffects := ElevatedGrantEffects(grant)
		if spec.ElevatedEffect != "" {
			if !slices.Equal(gotEffects, []api.ElevatedAccessEffect{spec.ElevatedEffect}) {
				t.Errorf("%q ElevatedGrantEffects = %v, want [%s]", cat, gotEffects, spec.ElevatedEffect)
			}
		} else if len(gotEffects) != 0 {
			t.Errorf("%q ElevatedGrantEffects = %v, want empty", cat, gotEffects)
		}
	}
}

func TestApprovalTargetKindsCoverageAxes(t *testing.T) {
	kinds := AllApprovalTargetKinds()
	if len(kinds) == 0 {
		t.Fatal("AllApprovalTargetKinds returned empty slice")
	}
	for _, kind := range kinds {
		target := ApprovalTarget{Kind: kind, Label: "subject"}
		axis := requiredCoverageAxis(target)
		if axis == "" {
			t.Errorf("target kind %q produced empty coverage axis", kind)
		}
		if kind == ApprovalTargetPath {
			readTarget := ApprovalTarget{Kind: kind, Label: "subject", Details: map[string]any{"access": string(pathgrant.AccessRead)}}
			if got := requiredCoverageAxis(readTarget); got != axisReadPath {
				t.Errorf("path(read) axis = %q, want %q", got, axisReadPath)
			}
			writeTarget := ApprovalTarget{Kind: kind, Label: "subject", Details: map[string]any{"access": string(pathgrant.AccessWrite)}}
			if got := requiredCoverageAxis(writeTarget); got != axisWritePath {
				t.Errorf("path(write) axis = %q, want %q", got, axisWritePath)
			}
		}
	}
	if got := requiredCoverageAxis(ApprovalTarget{Kind: ApprovalTargetKind("unlisted")}); got != axisAction {
		t.Errorf("unlisted target kind axis = %q, want %q", got, axisAction)
	}
	if got := ApprovalTargetKindControlPlane(confine.AccessRead); got != ApprovalTargetControlPlaneRead {
		t.Errorf("control plane read kind = %q", got)
	}
	if got := ApprovalTargetKindControlPlane(confine.AccessWrite); got != ApprovalTargetControlPlaneWrite {
		t.Errorf("control plane write kind = %q", got)
	}
	if got := ApprovalTargetKindControlPlane(confine.FilesystemAccess("other")); got != ApprovalTargetKind("control_plane_other") {
		t.Errorf("control plane other kind = %q", got)
	}
	if got := controlPlaneCoverageAxis(confine.AccessRead); got != axisControlPlaneRead {
		t.Errorf("control plane read axis = %q", got)
	}
	if got := controlPlaneCoverageAxis(confine.AccessWrite); got != axisControlPlaneWrite {
		t.Errorf("control plane write axis = %q", got)
	}
	if got := controlPlaneCoverageAxis(confine.FilesystemAccess("other")); got != coverageAxis("control_plane_other") {
		t.Errorf("control plane other axis = %q", got)
	}
}

func TestQuietLabelCoversAllApprovalGatesAndUnobservedKinds(t *testing.T) {
	secret := &SecretScreen{RuleTitle: "API key", DestinationLabel: "api.example.com", SurfaceLabel: "HTTP"}
	for _, g := range api.AllApprovalGateValues() {
		reason := gate.Reason{Gate: g, Subject: "example"}
		switch g {
		case api.GateOutsideRootsWrite:
			reason.FileMode = gate.ModeWrite
			reason.FileDir = "/tmp/out"
		case api.GateOutsideRootsRead:
			reason.FileMode = gate.ModeRead
			reason.FileDir = "/tmp/in"
		case api.GateUserRule:
			reason.RuleCategory = "host"
			reason.RulePattern = "example.com"
		}
		if got := quietLabel(reason, nil); got == "" {
			t.Errorf("gate %s quietLabel(nil) = empty", g)
		}
		if got := quietLabel(reason, secret); got == "" {
			t.Errorf("gate %s quietLabel(secret) = empty", g)
		}
		if g == api.GateOutsideRootsWrite || g == api.GateUserRule {
			fallback := gate.Reason{Gate: g, Subject: "plain"}
			if got := quietLabel(fallback, nil); got != "plain" {
				t.Errorf("gate %s fallback quietLabel = %q, want plain", g, got)
			}
		}
	}
	if got := quietLabel(gate.Reason{Gate: api.ApprovalGate("unknown"), Subject: "raw"}, nil); got != "raw" {
		t.Errorf("unknown gate quietLabel = %q, want raw", got)
	}
	if got := quietLabel(gate.Reason{Gate: api.ApprovalGate("unknown"), Subject: "raw"}, secret); got == "" {
		t.Error("unknown gate quietLabel with secret = empty")
	}
	for _, kind := range gate.AllUnobservedChannelKinds() {
		reason := gate.Reason{
			Gate:           api.GateUnobservedChannel,
			Subject:        string(kind),
			UnobservedKind: kind,
		}
		if got := quietLabel(reason, nil); got == "" {
			t.Errorf("unobserved kind %s quietLabel = empty", kind)
		}
	}
}
