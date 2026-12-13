package gate

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestProcessAccessVocabularyRoundTrip(t *testing.T) {
	for _, access := range AllProcessAccessValues() {
		parsed, ok := ParseProcessAccess(string(access))
		if !ok || parsed != access {
			t.Errorf("ParseProcessAccess(%q) = (%q, %v), want (%q, true)", access, parsed, ok, access)
		}
	}
	if parsed, ok := ParseProcessAccess("unknown"); ok || parsed != "" {
		t.Errorf("ParseProcessAccess(unknown) = (%q, %v), want (\"\", false)", parsed, ok)
	}
}

func TestUnobservedChannelKindsDeclaredSpecs(t *testing.T) {
	for _, kind := range AllUnobservedChannelKinds() {
		spec, ok := UnobservedChannelSpecFor(kind)
		if !ok || spec.Kind != kind {
			t.Fatalf("UnobservedChannelSpecFor(%q) = (%+v, %v)", kind, spec, ok)
		}
		if kind == UnobservedNativeProcess {
			for _, access := range AllProcessAccessValues() {
				seg := string(api.GateUnobservedChannel) + ":" + string(kind) + ":" + string(access)
				reason, parsed := ParseReasonSegment(seg)
				if !parsed || reason.Gate != api.GateUnobservedChannel || reason.UnobservedKind != kind || reason.ProcessAccess != access {
					t.Fatalf("ParseReasonSegment(%q) = (%+v, %v)", seg, reason, parsed)
				}
				if reason.Segment() != seg {
					t.Errorf("Segment() = %q, want %q", reason.Segment(), seg)
				}
				if !reason.ExactActionQuiet() {
					t.Errorf("%q ExactActionQuiet = false, want true", seg)
				}
				effects := reason.ElevatedEffects()
				if access == ProcessAccessSignal {
					if !slices.Equal(effects, []api.ElevatedAccessEffect{api.ElevatedAccessEffectProcessControl}) {
						t.Errorf("signal effects = %v", effects)
					}
				} else if len(effects) != 0 {
					t.Errorf("%s effects = %v, want empty", access, effects)
				}
			}
			continue
		}
		subject := string(kind)
		if kind == UnobservedSockets {
			subject = UnobservedSocketsPrefix + "abc123"
		}
		seg := string(api.GateUnobservedChannel) + ":" + subject
		reason, parsed := ParseReasonSegment(seg)
		if !parsed || reason.Gate != api.GateUnobservedChannel || reason.UnobservedKind != kind {
			t.Fatalf("ParseReasonSegment(%q) = (%+v, %v)", seg, reason, parsed)
		}
		if reason.Segment() != seg {
			t.Errorf("Segment() = %q, want %q", reason.Segment(), seg)
		}
		if reason.ExactActionQuiet() != spec.ExactActionQuiet {
			t.Errorf("%q ExactActionQuiet = %v, want %v", kind, reason.ExactActionQuiet(), spec.ExactActionQuiet)
		}
		effects := reason.ElevatedEffects()
		if spec.ElevatedEffect != "" {
			if !slices.Equal(effects, []api.ElevatedAccessEffect{spec.ElevatedEffect}) {
				t.Errorf("%q ElevatedEffects = %v, want [%s]", kind, effects, spec.ElevatedEffect)
			}
		} else if len(effects) != 0 {
			t.Errorf("%q ElevatedEffects = %v, want empty", kind, effects)
		}
	}
}

func TestDecisionParsedReasonsAndLeadFactKeys(t *testing.T) {
	keys := LeadFactKeys()
	if len(keys) == 0 {
		t.Fatal("LeadFactKeys returned empty slice")
	}
	var nilDecision *Decision
	if nilDecision.IsExecutionBoundary() {
		t.Error("nil Decision.IsExecutionBoundary = true, want false")
	}
	if len(nilDecision.ParsedReasons()) != 0 {
		t.Error("nil Decision.ParsedReasons should be empty")
	}
	if (&Decision{Cited: []Fact{{Key: FactKeyFileExists}}}).IsExecutionBoundary() {
		t.Error("non-boundary fact reported IsExecutionBoundary")
	}
	if !(&Decision{Cited: []Fact{{Key: FactKeyBoundaryExecution}}}).IsExecutionBoundary() {
		t.Error("boundary.execution fact did not report IsExecutionBoundary")
	}
	if _, ok := ParseReasonSegment("no_colon"); ok {
		t.Error("ParseReasonSegment accepted segment without colon")
	}
	if (Reason{}).Segment() != "" {
		t.Error("empty Reason.Segment should be empty")
	}
	if len((Reason{Gate: api.GateFirstHost, Subject: "example.com"}).ElevatedEffects()) != 0 {
		t.Error("non-unobserved reason should have no elevated effects")
	}
	if len((Reason{Gate: api.GateUnobservedChannel, UnobservedKind: UnobservedChannelKind("unknown")}).ElevatedEffects()) != 0 {
		t.Error("unknown unobserved kind should have no elevated effects")
	}
	for _, g := range api.AllApprovalGateValues() {
		subject := "item"
		switch g {
		case api.GateOutsideRootsWrite:
			subject = string(ModeWrite) + ":/tmp/dir"
		case api.GateOutsideRootsRead:
			subject = string(ModeRead) + ":/tmp/dir"
		case api.GateUserRule:
			subject = "host:example.com"
		}
		d := &Decision{Primary: g, ReasonKey: string(g) + ":" + subject}
		parsed := d.ParsedReasons()
		if len(parsed) != 1 || parsed[0].Gate != g {
			t.Errorf("gate %s: ParsedReasons() = %+v", g, parsed)
		}
		if g == api.GateOutsideRootsWrite && (parsed[0].FileMode != ModeWrite || parsed[0].FileDir != "/tmp/dir") {
			t.Errorf("outside_roots_write parsed = %+v", parsed[0])
		}
		if g == api.GateUserRule && (parsed[0].RuleCategory != "host" || parsed[0].RulePattern != "example.com") {
			t.Errorf("user_rule parsed = %+v", parsed[0])
		}
		d.Reasons = parsed
		if got := d.ParsedReasons(); !slices.Equal(got, parsed) {
			t.Errorf("populated Reasons round-trip = %+v, want %+v", got, parsed)
		}
	}
}
