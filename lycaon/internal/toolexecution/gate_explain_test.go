package toolexecution

import (
	"github.com/lycaon/lycaon/internal/toolapproval"

	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestEveryGateHasExplainCopy(t *testing.T) {
	for _, g := range api.AllApprovalGateValues() {
		decision := &gate.Decision{
			Primary: g,
			Cited:   []gate.Fact{{Key: "detection.rule", Value: "a rule", Source: "test"}},
		}
		out := toolapproval.ExplainGate(toolapproval.ApprovalExplanation{}, decision)
		if strings.TrimSpace(out.What) == "" {
			t.Errorf("%s: no explain copy — the card would show no reason", g)
		}
	}
}

func TestExplainGateOutsideRootsUsesReadFraming(t *testing.T) {
	out := toolapproval.ExplainGate(toolapproval.ApprovalExplanation{
		What:      "Change files outside attached folders at /tmp/notes.md.",
		AllowLine: "changing files outside attached folders",
	}, &gate.Decision{
		Primary: api.GateOutsideRootsRead,
		Cited: []gate.Fact{
			{Key: "file.mode", Value: "read", Source: "boundary"},
			{Key: "file.path", Value: "/tmp/notes.md", Source: "boundary"},
		},
	})
	if strings.Contains(out.What, "Change files") {
		t.Fatalf("read outside_roots must not say Change: %q", out.What)
	}
	if out.AllowLine != "reading files outside attached folders" {
		t.Fatalf("AllowLine = %q", out.AllowLine)
	}
}

func TestExplainGateOutsideRootsWrite(t *testing.T) {
	out := toolapproval.ExplainGate(toolapproval.ApprovalExplanation{}, &gate.Decision{
		Primary: api.GateOutsideRootsWrite,
		Cited: []gate.Fact{
			{Key: "file.mode", Value: "write", Source: "boundary"},
			{Key: "file.path", Value: "/tmp/notes.md", Source: "boundary"},
		},
	})
	if !strings.Contains(strings.ToLower(out.What), "this writes outside the folders you attached") {
		t.Fatalf("write outside_roots What = %q", out.What)
	}
}

func TestExplainGateRemotePackageExecutionCountsTheSet(t *testing.T) {
	decisionFor := func(coordinates ...string) *gate.Decision {
		cited := []gate.Fact{{Key: "package.manager", Value: "pip", Source: "test"}}
		for _, c := range coordinates {
			cited = append(cited, gate.Fact{Key: "package.coordinate", Value: c, Source: "test"})
		}
		return &gate.Decision{Primary: api.GateRemotePackageExecution, Cited: cited}
	}

	one := toolapproval.ExplainGate(toolapproval.ApprovalExplanation{}, decisionFor("pip@26.2.1"))
	if !strings.Contains(one.What, "the package version shown above") {
		t.Fatalf("single package What = %q", one.What)
	}

	many := toolapproval.ExplainGate(toolapproval.ApprovalExplanation{}, decisionFor(
		"pip@26.2.1", "pytest@9.1.1", "python-dotenv@1.2.3", "requests@2.34.2",
	))
	if !strings.Contains(many.What, "the 4 package versions shown above") {
		t.Fatalf("package set What = %q", many.What)
	}
	if strings.Contains(many.IfWrong, "approving a different version requires") {
		t.Fatalf("package set IfWrong still reads as one package: %q", many.IfWrong)
	}
}

// For every declared effect location and recovery, plus a missing and an
// undeclared value of each: declared pairs each get their own copy, and any
// missing or undeclared value gets the external, unrecoverable copy.
func TestExplainDetectionFollowsCitedEffect(t *testing.T) {
	explain := func(location, recovery string) string {
		return toolapproval.ExplainGate(toolapproval.ApprovalExplanation{}, &gate.Decision{
			Primary: api.GateAuthorityMisuse,
			Cited: []gate.Fact{
				{Key: "detection.rule", Value: "rule", Source: "detection_pack"},
				{Key: "effect.location", Value: location, Source: "detection_pack"},
				{Key: "effect.recovery", Value: recovery, Source: "detection_pack"},
			},
		}).IfWrong
	}
	bools := []bool{false, true}
	locations := []string{"", "elsewhere"}
	recoveries := []string{"", "maybe"}
	declared := map[string]bool{}
	for _, b := range bools {
		locations = append(locations, string(gate.EffectLocationOf(b)))
		recoveries = append(recoveries, string(gate.EffectRecoveryOf(b)))
		declared[string(gate.EffectLocationOf(b))] = true
		declared[string(gate.EffectRecoveryOf(b))] = true
	}
	highest := explain(string(gate.EffectLocationOf(true)), string(gate.EffectRecoveryOf(true)))
	copies := map[string]bool{}
	for _, location := range locations {
		for _, recovery := range recoveries {
			got := explain(location, recovery)
			if declared[location] && declared[recovery] {
				if copies[got] {
					t.Errorf("%s/%s shares its copy with another declared pair: %q", location, recovery, got)
				}
				copies[got] = true
				continue
			}
			if got != highest {
				t.Errorf("%q/%q = %q, want the highest-risk copy %q", location, recovery, got, highest)
			}
		}
	}
}

func TestExplainGateWithoutADecisionIsUnchanged(t *testing.T) {
	base := toolapproval.ApprovalExplanation{What: "run a command"}
	if got := toolapproval.ExplainGate(base, nil); got != base {
		t.Fatalf("copy changed without a decision: %+v", got)
	}
}
