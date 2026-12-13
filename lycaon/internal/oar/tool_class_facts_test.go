package oar

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/policycode/policycodetest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// independentToolPropertyExpectation derives expected boolean tool properties
// directly from the native tool manifest without calling toolcontract.InvocationClassesOf.
func independentToolPropertyExpectation(cfg *nativemanifest.Config, name string) map[string]bool {
	declared := cfg.ToolClassesOf(name)
	var row nativemanifest.ToolContractRow
	inCatalog := false
	for _, r := range cfg.ToolContractRows() {
		if r.Tool == name {
			row = r
			inCatalog = true
			break
		}
	}
	return map[string]bool{
		"paintedwolf.tool_is_task":           slices.Contains(declared, "task_dispatch"),
		"paintedwolf.tool_is_delegation":     slices.Contains(declared, "delegation"),
		"paintedwolf.tool_is_python":         slices.Contains(declared, "python_execution"),
		"paintedwolf.tool_is_program":        slices.Contains(declared, "program_execution"),
		"paintedwolf.tool_is_state":          inCatalog && row.Owner == "workflow_state",
		"paintedwolf.tool_is_handoff":        inCatalog && row.Owner == "handoff",
		"paintedwolf.tool_payload_chunkable": inCatalog && row.ChunkablePayload,
	}
}

// Every compiled contract, and a tool outside the catalog under each name
// shape a class once matched by prefix, publishes exactly the class facts its
// catalog rows declare through HF01's typed bindings and real compiled OAR rules.
func TestToolClassFactsFollowCatalogDeclarations(t *testing.T) {
	t.Parallel()
	cfg, err := nativemanifest.Load()
	testutil.FailErr(t, "load native tool manifest", err)
	decl := InstalledEngineDeclaration()
	if decl == nil {
		t.Fatal("installed engine declaration is nil")
	}

	var propFacts []HostFactDecl
	for _, f := range decl.HostFacts {
		if strings.TrimSpace(f.ToolProperty) != "" {
			propFacts = append(propFacts, f)
		}
	}
	if len(propFacts) == 0 {
		t.Fatal("installed engine declaration has no tool_property facts")
	}

	// Build one real compiled OAR pipeline per declared tool_property fact.
	pipelines := make(map[string]*GuardPipeline, len(propFacts))
	for _, f := range propFacts {
		ruleID := "TOOL_PROP_" + strings.ToUpper(f.ToolProperty)
		rule := &Rule{
			SpecVersion: "1.0",
			ID:          ruleID,
			Code:        policycodetest.Declare(t, ruleID),
			Kind:        KindPolicy,
			Anchor:      AnchorToolPreInvoke,
			When:        f.Name,
			Effect:      oarcore.EffectBlock,
			Enforcement: "enforce",
		}
		p := NewGuardPipeline(NewRuleSet([]*Rule{rule}), nil, nil)
		p.EnableAnchor(AnchorToolPreInvoke)
		pipelines[f.Name] = p
	}

	var names []string
	for _, row := range cfg.ToolContractRows() {
		names = append(names, row.Tool)
	}
	names = append(names, "state_x", "handoff_x", "mcp__srv__state_x", "ext_handoff_x")

	// Track distinguishing pairs across all real catalog tools to prove no two
	// same-type boolean bindings can be swapped without failing this test.
	distinguished := make(map[string]bool)
	for _, name := range names {
		want := independentToolPropertyExpectation(&cfg, name)
		gc := NewGuardContext()
		gc.Anchor = AnchorToolPreInvoke
		gc.Invocation.Tool = name
		gc.DeriveToolClassFacts()

		for _, f := range propFacts {
			wantVal, known := want[f.Name]
			if !known {
				t.Fatalf("declared tool_property fact %s missing from independent manifest expectation", f.Name)
			}
			res, evalErr := pipelines[f.Name].EvaluateBlock(context.Background(), AnchorToolPreInvoke, gc)
			testutil.FailErr(t, "evaluate tool_property rule "+f.Name+" for "+name, evalErr)
			fired := res != nil && res.Decision != nil && res.Decision.Effect == oarcore.EffectBlock
			if fired != wantVal {
				t.Errorf("%s: compiled OAR rule for %s fired=%v, manifest declares %v", name, f.Name, fired, wantVal)
			}
		}

		for i, a := range propFacts {
			for j, b := range propFacts {
				if i == j {
					continue
				}
				if want[a.Name] != want[b.Name] {
					distinguished[a.Name+"|"+b.Name] = true
				}
			}
		}
	}

	for i, a := range propFacts {
		for j, b := range propFacts {
			if i == j {
				continue
			}
			if !distinguished[a.Name+"|"+b.Name] {
				t.Errorf("no catalog tool distinguishes same-type tool_property facts %s and %s", a.Name, b.Name)
			}
		}
	}
}

func TestToolPropertyBindingsAssembleAndRejectMissing(t *testing.T) {
	t.Parallel()
	installed := InstalledEngineDeclaration()
	if installed == nil {
		t.Fatal("installed engine declaration is nil")
	}
	bindings, err := HostBindings(installed)
	testutil.FailErr(t, "assemble host bindings", err)

	// Every declared tool_property fact must be bound to toolcontract.ToolPropertySourceSymbol.
	declaredCount := 0
	for _, f := range installed.HostFacts {
		if strings.TrimSpace(f.ToolProperty) == "" {
			continue
		}
		declaredCount++
		regs := bindings.FactBindings(f.Name)
		if len(regs) != 1 {
			t.Fatalf("%s: expected 1 binding, got %d", f.Name, len(regs))
		}
		if regs[0].Source.Kind != SourceCatalogProperty || regs[0].Source.Symbol != toolcontract.ToolPropertySourceSymbol {
			t.Fatalf("%s: unexpected source %+v", f.Name, regs[0].Source)
		}
		if regs[0].Authority != AuthorityAuthoritative || !regs[0].Applicability.AllApplicableAnchors {
			t.Fatalf("%s: unexpected binding metadata %+v", f.Name, regs[0])
		}
	}
	if declaredCount != len(toolcontract.ToolPropertyBindings()) {
		t.Fatalf("declared tool_property count = %d, domain bindings = %d", declaredCount, len(toolcontract.ToolPropertyBindings()))
	}

	// Omitting any tool_property binding from assembly must fail independently via requiredHostTargets.
	env, err := installed.Environment()
	testutil.FailErr(t, "installed environment", err)
	allRegs, err := buildHostBindingRegistrations(installed, env)
	testutil.FailErr(t, "build host binding registrations", err)
	for _, b := range toolcontract.ToolPropertyBindings() {
		filtered := make([]BindingRegistration, 0, len(allRegs)-1)
		for _, r := range allRegs {
			if r.Kind == BindingKindFact && r.Name == b.FactName {
				continue
			}
			filtered = append(filtered, r)
		}
		if _, err := assembleHostBindings(installed, env, filtered); err == nil || !strings.Contains(err.Error(), b.FactName) {
			t.Fatalf("omitting %s should fail assembly naming the fact, got: %v", b.FactName, err)
		}
	}

	// Adding an unbound tool_property declaration must fail HostBindings.
	extra := *installed
	extra.HostFacts = append(slices.Clone(installed.HostFacts), HostFactDecl{
		Name:         "paintedwolf.tool_is_unbound_probe",
		Type:         "bool",
		ToolProperty: "unbound_probe",
	})
	if _, err := HostBindings(&extra); err == nil || !strings.Contains(err.Error(), "paintedwolf.tool_is_unbound_probe") {
		t.Fatalf("unbound tool_property declaration should fail assembly, got: %v", err)
	}

	// Duplicate tool_property declarations must fail Environment validation.
	dup := *installed
	dup.HostFacts = append(slices.Clone(installed.HostFacts), HostFactDecl{
		Name:         "paintedwolf.tool_is_duplicate_probe",
		Type:         "bool",
		ToolProperty: "task",
	})
	if _, err := dup.Environment(); err == nil || !strings.Contains(err.Error(), "duplicate tool property") {
		t.Fatalf("duplicate tool_property declaration should fail Environment, got: %v", err)
	}
}

func TestToolPropertyBindingsBlockRawPublicationBypasses(t *testing.T) {
	t.Parallel()
	installed := InstalledEngineDeclaration()
	if installed == nil {
		t.Fatal("installed engine declaration is nil")
	}

	// Attempt to spoof every declared tool_property fact via ObservationData and Published
	// on an unknown tool whose catalog properties are all false.
	gc := NewGuardContext()
	gc.Anchor = AnchorToolPreInvoke
	gc.Invocation.Tool = "unknown_spoof_tool"
	gc.ObservationData = map[string]any{}
	gc.Published = map[string]any{}
	for _, b := range toolcontract.ToolPropertyBindings() {
		bare := BareFactName(b.FactName)
		gc.ObservationData[bare] = true
		gc.ObservationData[b.FactName] = true
		gc.Published[bare] = true
		gc.Published[b.FactName] = true
	}

	act, err := activationWithDeclaration(gc, installed)
	testutil.FailErr(t, "activation with spoofed raw maps", err)
	for _, b := range toolcontract.ToolPropertyBindings() {
		if got, ok := act[b.FactName].(bool); !ok || got {
			t.Errorf("%s: raw bypass leaked into activation (%v, ok=%v), want false", b.FactName, act[b.FactName], ok)
		}
	}

	// Verify fixture type mismatch and undeclared anchor are rejected through the typed publisher.
	gcBadType := factsToContext(map[string]any{
		"tool":          "unknown_spoof_tool",
		"anchor":        AnchorToolPreInvoke,
		"tool_is_state": "not-a-bool",
	})
	if _, err := activationWithDeclaration(gcBadType, installed); err == nil || !strings.Contains(err.Error(), "does not match declared type") {
		t.Fatalf("expected type mismatch error for non-bool tool_property fixture, got: %v", err)
	}

	gcBadAnchor := NewGuardContext()
	gcBadAnchor.Anchor = "undeclared.anchor"
	gcBadAnchor.Invocation.Tool = "read_file"
	if _, err := activationWithDeclaration(gcBadAnchor, installed); err == nil || !strings.Contains(err.Error(), "undeclared anchor") {
		t.Fatalf("expected undeclared anchor error, got: %v", err)
	}
}
