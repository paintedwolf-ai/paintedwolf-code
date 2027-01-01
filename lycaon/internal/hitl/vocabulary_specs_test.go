package hitl

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/testutil/enumvalues"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestExecutionCapabilitySpecsAndElevatedEffects(t *testing.T) {
	if len(executionCapabilityRegistry) == 0 {
		t.Fatal("executionCapabilityRegistry is empty")
	}
	for _, entry := range executionCapabilityRegistry {
		capName := entry.Capability
		spec, ok := ExecutionCapabilitySpecFor(string(capName))
		if !ok || spec.Capability != capName {
			t.Fatalf("ExecutionCapabilitySpecFor(%q) = (%+v, %v)", capName, spec, ok)
		}
		if got := ExecutionCapabilityCoverage(string(capName)); spec.Reach == "" || !strings.Contains(got, spec.Reach) {
			t.Errorf("%q coverage = %q, want it to name %q", capName, got, spec.Reach)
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

func TestGrantEffectsPreserveDeclaredAndRecordedAuthority(t *testing.T) {
	for _, spec := range approvalGrantCategoryRegistry {
		recorded := []api.ElevatedAccessEffect{api.ElevatedAccessEffectProcessControl, api.ElevatedAccessEffectProcessControl}
		grant := ApprovalGrant{Predicate: ApprovalGrantPredicate{Category: spec.Category}, ElevatedEffects: recorded}
		if spec.ElevatedEffect != "" {
			grant.ElevatedEffects = append(grant.ElevatedEffects, spec.ElevatedEffect)
		}
		before := slices.Clone(grant.ElevatedEffects)
		effects := ElevatedGrantEffects(grant)
		if err := ValidateElevatedEffects(effects); err != nil {
			t.Fatalf("%q invalid effects: %v", spec.Category, err)
		}
		if !slices.Equal(before, grant.ElevatedEffects) || !slices.IsSorted(effects) || len(slices.Compact(slices.Clone(effects))) != len(effects) {
			t.Errorf("%q changed recorded effects or returned noncanonical effects %q", spec.Category, effects)
		}
		for _, effect := range before {
			if !slices.Contains(effects, effect) {
				t.Errorf("%q lost %q", spec.Category, effect)
			}
		}
		grant.ElevatedEffects = recorded
		if !slices.Equal(ElevatedGrantEffects(grant), effects) {
			t.Errorf("%q fixed effect depends on persisted copy", spec.Category)
		}
	}
}

func TestApprovalTargetKindsCoverageAxes(t *testing.T) {
	if len(approvalTargetRegistry) == 0 {
		t.Fatal("approvalTargetRegistry is empty")
	}
	for _, entry := range approvalTargetRegistry {
		kind := entry.Kind
		if kind == api.ApprovalTargetKindPath {
			readTarget := ApprovalTarget{Kind: kind, Label: "subject", Details: map[string]any{"access": string(pathgrant.AccessRead)}}
			if got, ok := requiredCoverageAxis(readTarget); !ok || got != axisReadPath {
				t.Errorf("path(read) axis = (%q, %v), want (%q, true)", got, ok, axisReadPath)
			}
			writeTarget := ApprovalTarget{Kind: kind, Label: "subject", Details: map[string]any{"access": string(pathgrant.AccessWrite)}}
			if got, ok := requiredCoverageAxis(writeTarget); !ok || got != axisWritePath {
				t.Errorf("path(write) axis = (%q, %v), want (%q, true)", got, ok, axisWritePath)
			}
			readDelta := []ApprovalAuthorityDelta{{
				Kind:  AuthorityGrant,
				Grant: &ApprovalGrant{Predicate: ApprovalGrantPredicate{Category: ApprovalGrantCategoryPath, Path: &pathgrant.Path{Path: "/tmp/a", Access: pathgrant.AccessRead}}},
			}}
			writeDelta := []ApprovalAuthorityDelta{{
				Kind:  AuthorityGrant,
				Grant: &ApprovalGrant{Predicate: ApprovalGrantPredicate{Category: ApprovalGrantCategoryPath, Path: &pathgrant.Path{Path: "/tmp/a", Access: pathgrant.AccessWrite}}},
			}}
			if !actionSetOptionContinues([]ApprovalTarget{readTarget}, readDelta) {
				t.Error("actionSetOptionContinues rejected valid path(read) with read grant")
			}
			if actionSetOptionContinues([]ApprovalTarget{readTarget}, writeDelta) {
				t.Error("actionSetOptionContinues accepted path(read) with write-only grant")
			}
			if !actionSetOptionContinues([]ApprovalTarget{writeTarget}, writeDelta) {
				t.Error("actionSetOptionContinues rejected valid path(write) with write grant")
			}
			if actionSetOptionContinues([]ApprovalTarget{writeTarget}, readDelta) {
				t.Error("actionSetOptionContinues accepted path(write) with read-only grant")
			}

			malformedPaths := []struct {
				name    string
				details map[string]any
			}{
				{name: "nil_details", details: nil},
				{name: "missing_access", details: map[string]any{}},
				{name: "empty_access", details: map[string]any{"access": ""}},
				{name: "unknown_access", details: map[string]any{"access": "delete"}},
				{name: "int_access", details: map[string]any{"access": 42}},
				{name: "typed_non_string_access", details: map[string]any{"access": pathgrant.AccessWrite}},
			}
			for _, tc := range malformedPaths {
				badTarget := ApprovalTarget{Kind: kind, Label: "subject", Details: tc.details}
				if got, ok := requiredCoverageAxis(badTarget); ok || got != "" {
					t.Errorf("path(%s) axis = (%q, %v), want (\"\", false)", tc.name, got, ok)
				}
				if actionSetOptionContinues([]ApprovalTarget{badTarget}, writeDelta) {
					t.Errorf("actionSetOptionContinues accepted malformed path(%s) with write grant", tc.name)
				}
				if actionSetOptionContinues([]ApprovalTarget{badTarget}, []ApprovalAuthorityDelta{{Kind: AuthorityCurrentAction}}) {
					t.Errorf("actionSetOptionContinues accepted malformed path(%s) with current_action", tc.name)
				}
			}
			continue
		}
		target := ApprovalTarget{Kind: kind, Label: "subject"}
		axis, ok := requiredCoverageAxis(target)
		if !ok || axis == "" {
			t.Errorf("target kind %q produced (%q, %v), want registered axis", kind, axis, ok)
		}
	}
	if got, ok := requiredCoverageAxis(ApprovalTarget{Kind: api.ApprovalTargetKind("unlisted")}); ok || got != "" {
		t.Errorf("unlisted target kind axis = (%q, %v), want (\"\", false)", got, ok)
	}
	if actionSetOptionContinues(
		[]ApprovalTarget{{Kind: api.ApprovalTargetKind("unlisted"), Label: "unknown"}},
		[]ApprovalAuthorityDelta{{Kind: AuthorityCurrentAction}},
	) {
		t.Error("actionSetOptionContinues accepted unlisted target kind; must refuse before any grant")
	}
	if got, ok := ApprovalTargetKindControlPlane(confine.AccessRead); !ok || got != api.ApprovalTargetKindControlPlaneRead {
		t.Errorf("control plane read kind = (%q, %v)", got, ok)
	}
	if got, ok := ApprovalTargetKindControlPlane(confine.AccessWrite); !ok || got != api.ApprovalTargetKindControlPlaneWrite {
		t.Errorf("control plane write kind = (%q, %v)", got, ok)
	}
	if got, ok := ApprovalTargetKindControlPlane(confine.FilesystemAccess("other")); ok || got != "" {
		t.Errorf("control plane other kind = (%q, %v), want (\"\", false)", got, ok)
	}
	if got, ok := controlPlaneCoverageAxis(confine.AccessRead); !ok || got != axisControlPlaneRead {
		t.Errorf("control plane read axis = (%q, %v)", got, ok)
	}
	if got, ok := controlPlaneCoverageAxis(confine.AccessWrite); !ok || got != axisControlPlaneWrite {
		t.Errorf("control plane write axis = (%q, %v)", got, ok)
	}
	if got, ok := controlPlaneCoverageAxis(confine.FilesystemAccess("other")); ok || got != "" {
		t.Errorf("control plane other axis = (%q, %v), want (\"\", false)", got, ok)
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
		default:
			// Remaining gates use the default reason.Subject fixture above.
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
	unobservedKinds, err := enumvalues.Of[gate.UnobservedChannelKind]()
	if err != nil {
		t.Fatalf("enumvalues.Of[UnobservedChannelKind]: %v", err)
	}
	for _, kind := range unobservedKinds {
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
