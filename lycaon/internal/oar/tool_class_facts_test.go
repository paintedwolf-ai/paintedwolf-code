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
		"paintedwolf.tool_changes_files":     inCatalog && slices.Contains(row.Capabilities, "file_change"),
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

func TestToolPropertyDeclarationContractEnforcedAtAssemblyAndRuntime(t *testing.T) {
	t.Parallel()
	installed := InstalledEngineDeclaration()
	if installed == nil {
		t.Fatal("installed engine declaration is nil")
	}

	cloneWithMutation := func(mutate func([]HostFactDecl)) *EngineDeclaration {
		d := *installed
		d.bindingCache = nil
		d.HostFacts = slices.Clone(installed.HostFacts)
		mutate(d.HostFacts)
		return &d
	}

	// 1. Same-type swap on existing names (tool_is_task <-> tool_is_python) must fail assembly.
	swapped := cloneWithMutation(func(facts []HostFactDecl) {
		for i := range facts {
			switch facts[i].Name {
			case "paintedwolf.tool_is_task":
				facts[i].ToolProperty = "python"
			case "paintedwolf.tool_is_python":
				facts[i].ToolProperty = "task"
			}
		}
	})
	if _, err := HostBindings(swapped); err == nil || !strings.Contains(err.Error(), "belongs to") {
		t.Fatalf("swapped tool_property bindings must fail HostBindings, got: %v", err)
	}

	// 2. Missing tool_property metadata on an existing tool-property fact name must fail assembly.
	missingMeta := cloneWithMutation(func(facts []HostFactDecl) {
		for i := range facts {
			if facts[i].Name == "paintedwolf.tool_is_task" {
				facts[i].ToolProperty = ""
			}
		}
	})
	if _, err := HostBindings(missingMeta); err == nil || !strings.Contains(err.Error(), "missing required tool_property") {
		t.Fatalf("missing tool_property metadata must fail HostBindings, got: %v", err)
	}

	// 3. Unknown unique tool_property key on an existing name must fail assembly.
	unknownKey := cloneWithMutation(func(facts []HostFactDecl) {
		for i := range facts {
			if facts[i].Name == "paintedwolf.tool_is_task" {
				facts[i].ToolProperty = "unknown_unique_key"
			}
		}
	})
	if _, err := HostBindings(unknownKey); err == nil || !strings.Contains(err.Error(), "unknown tool_property") {
		t.Fatalf("unknown tool_property key must fail HostBindings, got: %v", err)
	}

	// 4. Non-bool type on a declared tool_property fact must fail assembly.
	wrongType := cloneWithMutation(func(facts []HostFactDecl) {
		for i := range facts {
			if facts[i].Name == "paintedwolf.tool_is_task" {
				facts[i].Type = "string"
			}
		}
	})
	if _, err := HostBindings(wrongType); err == nil || !strings.Contains(err.Error(), "want bool") {
		t.Fatalf("non-bool tool_property fact must fail HostBindings, got: %v", err)
	}

	// 5. Partial conformance declaration preserves legitimate subsets, isolates bindings
	// per-catalog, and publishes from the real runtime InvocationClassesOf source.
	partial := *installed
	partial.bindingCache = nil
	partial.HostFacts = []HostFactDecl{
		{Name: "paintedwolf.tool_is_task", Type: "bool", ToolProperty: "task"},
	}
	partialBindings, err := HostBindings(&partial)
	testutil.FailErr(t, "partial conformance HostBindings", err)
	if len(partialBindings.FactBindings("paintedwolf.tool_is_task")) != 1 {
		t.Fatalf("partial declaration should bind paintedwolf.tool_is_task")
	}
	if len(partialBindings.FactBindings("paintedwolf.tool_is_python")) != 0 {
		t.Fatalf("partial declaration must not bind undeclared paintedwolf.tool_is_python")
	}
	if len(partialBindings.FactBindings("paintedwolf.tool_is_state")) != 0 {
		t.Fatalf("partial declaration must not bind undeclared paintedwolf.tool_is_state")
	}

	for _, tc := range []struct {
		tool string
		want bool
	}{
		{tool: "task", want: true},
		{tool: "python", want: false},
		{tool: "read_file", want: false},
	} {
		gc := NewGuardContext()
		gc.Anchor = AnchorToolPreInvoke
		gc.Invocation.Tool = tc.tool
		pub, act, err := publishOccurrence(gc, &partial)
		testutil.FailErr(t, "publishOccurrence partial "+tc.tool, err)
		if got, ok := act["paintedwolf.tool_is_task"].(bool); !ok || got != tc.want {
			t.Errorf("partial activation tool=%s: tool_is_task = %v (ok=%v), want %v", tc.tool, act["paintedwolf.tool_is_task"], ok, tc.want)
		}
		if _, leaked := act["paintedwolf.tool_is_python"]; leaked {
			t.Errorf("partial activation tool=%s: undeclared paintedwolf.tool_is_python leaked into activation", tc.tool)
		}
		if src := pub.writtenBy["paintedwolf.tool_is_task"]; src != toolcontract.ToolPropertySourceSymbol {
			t.Errorf("partial writtenBy[paintedwolf.tool_is_task] = %q, want %q", src, toolcontract.ToolPropertySourceSymbol)
		}
	}
}

func TestToolPropertyBindingsIgnoreConflictingAndAbsentObservationMetadata(t *testing.T) {
	t.Parallel()
	installed := InstalledEngineDeclaration()
	if installed == nil {
		t.Fatal("installed engine declaration is nil")
	}

	// Conflicting ObservationData.tool and raw tool_property keys cannot override
	// the invocation snapshot for a read-only tool.
	gcConflict := NewGuardContext()
	gcConflict.Anchor = AnchorToolPreInvoke
	gcConflict.Invocation.Tool = toolcontract.ToolRead
	gcConflict.ObservationData = map[string]any{
		"tool":                     toolcontract.ToolWrite,
		"tool_changes_files":       true,
		"paintedwolf.tool_is_task": true,
		"tool_payload_chunkable":   true,
	}
	pub, act, err := publishOccurrence(gcConflict, installed)
	testutil.FailErr(t, "publishOccurrence conflicting metadata", err)
	for _, fact := range []string{"paintedwolf.tool_changes_files", "paintedwolf.tool_is_task", "paintedwolf.tool_payload_chunkable"} {
		if got, ok := act[fact].(bool); !ok || got {
			t.Errorf("conflicting metadata %s = %v (ok=%v), want false", fact, act[fact], ok)
		}
		if src := pub.writtenBy[fact]; src != toolcontract.ToolPropertySourceSymbol {
			t.Errorf("conflicting metadata writtenBy[%s] = %q, want %q", fact, src, toolcontract.ToolPropertySourceSymbol)
		}
	}

	// Absent Invocation.Tool with ObservationData.tool set cannot invent tool properties.
	gcAbsent := NewGuardContext()
	gcAbsent.Anchor = AnchorToolPreInvoke
	gcAbsent.ObservationData = map[string]any{
		"tool":                           toolcontract.ToolTask,
		"tool_is_task":                   true,
		"paintedwolf.tool_changes_files": true,
	}
	_, actAbsent, err := publishOccurrence(gcAbsent, installed)
	testutil.FailErr(t, "publishOccurrence absent invocation tool", err)
	for _, b := range toolcontract.ToolPropertyBindings() {
		if got, ok := actAbsent[b.FactName].(bool); !ok || got {
			t.Errorf("absent invocation tool %s = %v (ok=%v), want false", b.FactName, actAbsent[b.FactName], ok)
		}
	}

	// Partial declaration omitting paintedwolf.tool_changes_files must not allow
	// diagnostic metadata to substitute the omitted property.
	partial := *installed
	partial.bindingCache = nil
	partial.HostFacts = []HostFactDecl{
		{Name: "paintedwolf.tool_is_task", Type: "bool", ToolProperty: "task"},
	}
	gcPartial := NewGuardContext()
	gcPartial.Anchor = AnchorToolPreInvoke
	gcPartial.Invocation.Tool = toolcontract.ToolRead
	gcPartial.ObservationData = map[string]any{
		"tool":               toolcontract.ToolWrite,
		"tool_changes_files": true,
	}
	_, actPartial, err := publishOccurrence(gcPartial, &partial)
	testutil.FailErr(t, "publishOccurrence partial with conflicting metadata", err)
	if _, leaked := actPartial["paintedwolf.tool_changes_files"]; leaked {
		t.Errorf("omitted tool_changes_files leaked from diagnostic metadata: %#v", actPartial["paintedwolf.tool_changes_files"])
	}
}
