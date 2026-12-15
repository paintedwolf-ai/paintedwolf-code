package oar

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestMixedAuthorityAssignmentEvaluatedAcrossEveryAnchor(t *testing.T) {
	decl := InstalledEngineDeclaration()
	env, err := decl.Environment()
	testutil.FailErr(t, "Environment", err)

	_, sortedAnchors := declaredEnvironmentAnchors(env)
	if !slices.Contains(sortedAnchors, AnchorCredentialAssignment) {
		t.Fatalf("installed declaration missing %s anchor", AnchorCredentialAssignment)
	}

	// Verify diagnosticProjectionRegistrations includes paintedwolf.assignment
	// scoped exclusively to all non-credential declared anchors.
	diagRegs := diagnosticProjectionRegistrations(decl, env)
	var assignDiagReg *BindingRegistration
	for i := range diagRegs {
		if diagRegs[i].Name == "paintedwolf.assignment" {
			assignDiagReg = &diagRegs[i]
			break
		}
	}
	if assignDiagReg == nil {
		t.Fatal("diagnosticProjectionRegistrations missing mixed-authority paintedwolf.assignment")
	}
	if assignDiagReg.Authority != AuthorityDiagnostic || assignDiagReg.Source.Kind != SourceDiagnostic {
		t.Fatalf("diagnostic assignment registration = auth:%v kind:%v, want diagnostic/diagnostic", assignDiagReg.Authority, assignDiagReg.Source.Kind)
	}
	if assignDiagReg.Applicability.AllApplicableAnchors || slices.Contains(assignDiagReg.Applicability.Anchors, AnchorCredentialAssignment) {
		t.Fatalf("diagnostic assignment applicability must exclude %s, got %+v", AnchorCredentialAssignment, assignDiagReg.Applicability)
	}
	expectedNonCred := make([]string, 0, len(sortedAnchors)-1)
	for _, a := range sortedAnchors {
		if a != AnchorCredentialAssignment {
			expectedNonCred = append(expectedNonCred, a)
		}
	}
	if !slices.Equal(assignDiagReg.Applicability.Anchors, expectedNonCred) {
		t.Fatalf("diagnostic assignment anchors = %v, want %v", assignDiagReg.Applicability.Anchors, expectedNonCred)
	}

	bindings, err := decl.HostBindingSet()
	testutil.FailErr(t, "HostBindingSet", err)
	loader, err := NewLoader("")
	testutil.FailErr(t, "NewLoader", err)
	loader.SetDeclaration(decl)

	compileAssignmentRule := func(id, onAnchor, localAnchor, wantValue string) *GuardPipeline {
		t.Helper()
		ruleYAML := fmt.Sprintf(`spec_version: "1.0"
id: %s
on: %s
kind: policy
selector: {}
effect: block
requires_facts:
  - paintedwolf.assignment
when: 'paintedwolf.assignment == %q'
what: assignment matched %s
`, id, onAnchor, wantValue, wantValue)
		rule := compileTestRuleYAML(t, loader, id, ruleYAML)
		pipe := NewGuardPipeline(NewRuleSet([]*Rule{rule}), loader, NewCounterStore())
		pipe.EnableAnchor(localAnchor)
		return pipe
	}

	const (
		authVal = "AUTH_CRED_ASSIGNMENT"
		diagVal = "DIAG_CONFLICT_ASSIGNMENT"
	)
	assignKey := NewFactKey[string]("paintedwolf.assignment", oarcore.TypeString)

	for _, localAnchor := range sortedAnchors {
		t.Run(localAnchor, func(t *testing.T) {
			onAnchor := decl.CoreAnchorFor(localAnchor)
			if onAnchor == "" {
				onAnchor = localAnchor
			}

			authPipe := compileAssignmentRule("ASSIGN_AUTH_MATCH", onAnchor, localAnchor, authVal)
			diagPipe := compileAssignmentRule("ASSIGN_DIAG_MATCH", onAnchor, localAnchor, diagVal)

			gc := NewGuardContext()
			gc.Anchor = localAnchor
			gc.Credential.Assignment = authVal
			gc.ObservationData = map[string]any{"assignment": diagVal}

			authRes, err := authPipe.EvaluateBlock(context.Background(), localAnchor, gc)
			testutil.FailErr(t, "evaluate auth rule", err)
			diagRes, err := diagPipe.EvaluateBlock(context.Background(), localAnchor, gc)
			testutil.FailErr(t, "evaluate diag rule", err)

			pub, err := bindings.NewPublisher(EvaluationContext{Anchor: localAnchor})
			testutil.FailErr(t, "NewPublisher", err)
			credPub, err := pub.forSource(CredentialSourceSymbol)
			testutil.FailErr(t, "ForSource credential", err)

			if localAnchor == AnchorCredentialAssignment {
				if authRes.Decision == nil || authRes.Decision.Rule != "ASSIGN_AUTH_MATCH" {
					t.Fatalf("%s: expected authoritative assignment rule to fire, got %+v", localAnchor, authRes.Decision)
				}
				if diagRes.Decision != nil {
					t.Fatalf("%s: conflicting diagnostic assignment must not fire rule, got %+v", localAnchor, diagRes.Decision)
				}
				if err := pub.publishDiagnosticValue(assignKey.Name, diagVal, DiagnosticProjectionSourceSymbol); err == nil {
					t.Fatalf("%s: diagnostic publisher must not publish paintedwolf.assignment at credential anchor", localAnchor)
				}
				testutil.FailErr(t, "credential publisher at credential anchor", PublishFact(credPub, assignKey, authVal))
				return
			}

			if diagRes.Decision == nil || diagRes.Decision.Rule != "ASSIGN_DIAG_MATCH" {
				t.Fatalf("%s: expected diagnostic assignment rule to fire on non-credential anchor, got %+v", localAnchor, diagRes.Decision)
			}
			if authRes.Decision != nil {
				t.Fatalf("%s: credential assignment must not fire on non-credential anchor, got %+v", localAnchor, authRes.Decision)
			}
			if err := PublishFact(credPub, assignKey, authVal); err == nil {
				t.Fatalf("%s: credential publisher must not publish paintedwolf.assignment at non-credential anchor", localAnchor)
			}
			testutil.FailErr(t, "diagnostic publisher at non-credential anchor", pub.publishDiagnosticValue(assignKey.Name, diagVal, DiagnosticProjectionSourceSymbol))
		})
	}
}

func TestDiagnosticAndAuthoritativeFactIsolation(t *testing.T) {
	decl := InstalledEngineDeclaration()
	env, err := decl.Environment()
	testutil.FailErr(t, "Environment", err)
	bindings, err := decl.HostBindingSet()
	testutil.FailErr(t, "HostBindingSet", err)

	diagDeclared := make(map[string]bool)
	for _, f := range decl.HostFacts {
		if f.Diagnostic {
			diagDeclared[f.Name] = true
		}
	}
	if len(diagDeclared) == 0 {
		t.Fatal("installed declaration has no diagnostic: true host facts")
	}

	// 1. Every declared diagnostic fact stays strictly at AuthorityDiagnostic/SourceDiagnostic.
	for name := range diagDeclared {
		regs := bindings.FactBindings(name)
		if len(regs) == 0 {
			t.Fatalf("diagnostic fact %s has no binding", name)
		}
		for _, reg := range regs {
			if reg.Authority != AuthorityDiagnostic || reg.Source.Kind != SourceDiagnostic {
				t.Errorf("diagnostic fact %s acquired non-diagnostic registration: auth=%v kind=%v source=%s", name, reg.Authority, reg.Source.Kind, reg.Source.Symbol)
			}
		}
	}

	// 2. No ordinary authoritative host fact appears in diagnosticProjectionRegistrations.
	diagRegNames := make(map[string]bool)
	for _, reg := range diagnosticProjectionRegistrations(decl, env) {
		diagRegNames[reg.Name] = true
	}
	for _, f := range decl.HostFacts {
		if f.Diagnostic || f.Name == "paintedwolf.assignment" {
			continue
		}
		if diagRegNames[f.Name] {
			t.Errorf("authoritative host fact %s unexpectedly registered as diagnostic", f.Name)
		}
		for _, reg := range bindings.FactBindings(f.Name) {
			if reg.Authority == AuthorityDiagnostic || reg.Source.Kind == SourceDiagnostic {
				t.Errorf("authoritative host fact %s acquired diagnostic binding: %+v", f.Name, reg)
			}
		}
	}

	// 3. Authoritative publishers cannot write ordinary diagnostic facts.
	pubPre, err := bindings.NewPublisher(EvaluationContext{Anchor: AnchorToolPreInvoke})
	testutil.FailErr(t, "NewPublisher pre_invoke", err)
	for _, sym := range []string{SessionSourceSymbol, InvocationSourceSymbol, CredentialSourceSymbol} {
		sp, err := pubPre.forSource(sym)
		testutil.FailErr(t, "ForSource "+sym, err)
		if err := PublishFact(sp, NewFactKey[string]("paintedwolf.native_command", oarcore.TypeString), "spoof"); err == nil {
			t.Errorf("authoritative source %s must not write diagnostic fact paintedwolf.native_command", sym)
		}
	}

	// 4. Diagnostic publisher cannot write ordinary authoritative facts.
	for _, tc := range []struct {
		name string
		val  any
	}{
		{"paintedwolf.surface_execution_mode", "wrapup"},
		{"paintedwolf.refused_capability_families", int64(3)},
		{"paintedwolf.git_transport_outside_sandbox", true},
		{"paintedwolf.ssh_failure_outside_sandbox", true},
		{"paintedwolf.session_posture", "ask"},
		{"paintedwolf.tool_is_state", true},
		{"paintedwolf.review_reason", "spoofed"},
	} {
		if err := pubPre.publishDiagnosticValue(tc.name, tc.val, DiagnosticProjectionSourceSymbol); err == nil {
			t.Errorf("diagnostic publisher must not write authoritative fact %s", tc.name)
		}
	}

	// 5. Environment rejects a host fact marked both diagnostic and review_detail/tool_property.
	for _, bad := range []HostFactDecl{
		{Name: "paintedwolf.bad_diag_review", Type: "string", Diagnostic: true, ReviewDetail: "bad_detail"},
		{Name: "paintedwolf.bad_diag_tool", Type: "bool", Diagnostic: true, ToolProperty: "bad_prop"},
	} {
		mut := *decl
		mut.HostFacts = append(slices.Clone(decl.HostFacts), bad)
		if _, err := mut.Environment(); err == nil {
			t.Errorf("Environment accepted conflicting host fact declaration %+v", bad)
		}
	}
}

func TestTypedReasonsAndObservationDataSubstitutionRejection(t *testing.T) {
	decl := InstalledEngineDeclaration()
	loader, err := NewLoader("")
	testutil.FailErr(t, "NewLoader", err)
	loader.SetDeclaration(decl)

	compileBoolRule := func(id, fact string) *GuardPipeline {
		t.Helper()
		ruleYAML := fmt.Sprintf(`spec_version: "1.0"
id: %s
on: tool.pre_invoke
kind: policy
selector: {}
effect: block
requires_facts:
  - %s
when: '%s == true'
what: %s fired
`, id, fact, fact, id)
		rule := compileTestRuleYAML(t, loader, id, ruleYAML)
		pipe := NewGuardPipeline(NewRuleSet([]*Rule{rule}), loader, NewCounterStore())
		pipe.EnableAnchor(AnchorToolPreInvoke)
		return pipe
	}

	// 1. Free ObservationData (both "reason" and direct key) cannot spoof
	// grounding_escalated or worker_leg when the authoritative domain leaves them false.
	groundingPipe := compileBoolRule("GROUNDING_ESC_RULE", "paintedwolf.grounding_escalated")
	workerLegPipe := compileBoolRule("WORKER_LEG_RULE", "paintedwolf.worker_leg")

	gcSpoof := NewGuardContext()
	gcSpoof.Anchor = AnchorToolPreInvoke
	gcSpoof.ObservationData = map[string]any{
		"reason":              "grounding_escalated",
		"grounding_escalated": true,
		"worker_leg":          true,
	}
	resG, err := groundingPipe.EvaluateBlock(context.Background(), AnchorToolPreInvoke, gcSpoof)
	testutil.FailErr(t, "evaluate spoofed grounding_escalated", err)
	if resG.Decision != nil {
		t.Fatalf("ObservationData spoofed paintedwolf.grounding_escalated: %+v", resG.Decision)
	}
	resW, err := workerLegPipe.EvaluateBlock(context.Background(), AnchorToolPreInvoke, gcSpoof)
	testutil.FailErr(t, "evaluate spoofed worker_leg", err)
	if resW.Decision != nil {
		t.Fatalf("ObservationData spoofed paintedwolf.worker_leg: %+v", resW.Decision)
	}

	// Setting the actual typed domain fields fires the rules.
	gcReal := NewGuardContext()
	gcReal.Anchor = AnchorToolPreInvoke
	gcReal.Grounding.GroundingEscalated = true
	gcReal.Session.WorkerLeg = true
	resGReal, err := groundingPipe.EvaluateBlock(context.Background(), AnchorToolPreInvoke, gcReal)
	testutil.FailErr(t, "evaluate real grounding_escalated", err)
	if resGReal.Decision == nil || resGReal.Decision.Rule != "GROUNDING_ESC_RULE" {
		t.Fatalf("real grounding_escalated did not fire: %+v", resGReal.Decision)
	}
	resWReal, err := workerLegPipe.EvaluateBlock(context.Background(), AnchorToolPreInvoke, gcReal)
	testutil.FailErr(t, "evaluate real worker_leg", err)
	if resWReal.Decision == nil || resWReal.Decision.Rule != "WORKER_LEG_RULE" {
		t.Fatalf("real worker_leg did not fire: %+v", resWReal.Decision)
	}

	// 2. Parser JSON diagnostic flags come strictly from typed ContentObservation,
	// never from free ObservationData ("reason" or direct boolean key), and swap cleanly.
	newlinePipe := compileBoolRule("JSON_NEWLINE_RULE", "paintedwolf.json_unescaped_newline")
	endPipe := compileBoolRule("JSON_END_RULE", "paintedwolf.json_unexpected_end")
	escapePipe := compileBoolRule("JSON_ESCAPE_RULE", "paintedwolf.json_invalid_escape")

	gcParserSpoof := NewGuardContext()
	gcParserSpoof.Anchor = AnchorToolPreInvoke
	gcParserSpoof.ObservationData = map[string]any{
		"reason":                 "unescaped_newline",
		"json_unescaped_newline": true,
		"json_unexpected_end":    true,
		"json_invalid_escape":    true,
	}
	for _, tc := range []struct {
		name string
		pipe *GuardPipeline
	}{
		{"newline", newlinePipe},
		{"end", endPipe},
		{"escape", escapePipe},
	} {
		res, err := tc.pipe.EvaluateBlock(context.Background(), AnchorToolPreInvoke, gcParserSpoof)
		testutil.FailErr(t, "evaluate spoofed parser "+tc.name, err)
		if res.Decision != nil {
			t.Fatalf("ObservationData spoofed parser flag %s: %+v", tc.name, res.Decision)
		}
	}

	for _, diag := range []failure.ToolCallJSONDiagnostic{
		failure.ToolCallJSONDiagnosticUnescapedNewline,
		failure.ToolCallJSONDiagnosticUnexpectedEnd,
		failure.ToolCallJSONDiagnosticInvalidEscape,
		failure.ToolCallJSONDiagnostic("unescaped_newline trailing"),
		failure.ToolCallJSONDiagnosticNone,
	} {
		gcParser := NewGuardContext()
		gcParser.Anchor = AnchorToolPreInvoke
		gcParser.SetContentObservation(ContentObservation{ToolCallUnparsed: true, ToolCallDiagnostic: diag})
		for _, tc := range []struct {
			wantDiag failure.ToolCallJSONDiagnostic
			pipe     *GuardPipeline
		}{
			{failure.ToolCallJSONDiagnosticUnescapedNewline, newlinePipe},
			{failure.ToolCallJSONDiagnosticUnexpectedEnd, endPipe},
			{failure.ToolCallJSONDiagnosticInvalidEscape, escapePipe},
		} {
			res, err := tc.pipe.EvaluateBlock(context.Background(), AnchorToolPreInvoke, gcParser)
			testutil.FailErr(t, "evaluate typed parser "+string(diag)+"/"+string(tc.wantDiag), err)
			fired := res.Decision != nil
			if want := (diag == tc.wantDiag); fired != want {
				t.Fatalf("diagnostic %q -> rule %s fired=%v, want %v", diag, tc.wantDiag, fired, want)
			}
		}
	}

	// 3. Malformed values for selected declared diagnostic bindings report the mismatch
	// instead of silently coercing or dropping, while unrelated opaque metadata stays opaque.
	for _, tc := range []struct {
		key string
		val any
	}{
		{"native_command", map[string]any{"not": "a string"}},
		{"parse_paths", []any{"ok.go", 42}},
		{"source_line", 1.5},
	} {
		gcMalformed := NewGuardContext()
		gcMalformed.Anchor = AnchorToolPreInvoke
		gcMalformed.ObservationData = map[string]any{tc.key: tc.val}
		if _, err := activationWithDeclaration(gcMalformed, decl); err == nil {
			t.Errorf("malformed diagnostic %s (%T) must fail activation instead of silently coercing/continuing", tc.key, tc.val)
		}
	}
	gcOpaque := NewGuardContext()
	gcOpaque.Anchor = AnchorToolPreInvoke
	gcOpaque.ObservationData = map[string]any{"unrelated_opaque_detail": map[string]any{"k": 1}}
	if _, err := activationWithDeclaration(gcOpaque, decl); err != nil {
		t.Fatalf("unrelated opaque diagnostic metadata should remain opaque without failing activation: %v", err)
	}

	// 4. publishDerivedMap fails closed on genuinely undeclared publications.
	bindings, err := decl.HostBindingSet()
	testutil.FailErr(t, "HostBindingSet", err)
	pub, err := bindings.NewPublisher(EvaluationContext{Anchor: AnchorToolPreInvoke})
	testutil.FailErr(t, "NewPublisher", err)
	if err := publishDerivedMap(pub, InvocationRecoverySourceSymbol, map[string]any{"paintedwolf.undeclared_derived_probe": true}); err == nil {
		t.Fatal("publishDerivedMap must fail closed on undeclared derived publication")
	}
}

func TestInstalledDeclarationStructuralBindingAndParsedRuleParity(t *testing.T) {
	decl := InstalledEngineDeclaration()
	env, err := decl.Environment()
	testutil.FailErr(t, "Environment", err)
	bindings, err := HostBindings(decl)
	testutil.FailErr(t, "HostBindings", err)

	// Every declared fact and function in the effective environment has a validated binding.
	for name := range env.Facts {
		if len(bindings.FactBindings(name)) == 0 {
			t.Errorf("declared fact %s has no bound producer", name)
		}
	}
	for name := range env.Functions {
		if len(bindings.FunctionBindings(name)) == 0 {
			t.Errorf("declared function %s has no bound producer", name)
		}
	}

	// Every parsed reference from every shipped stock rule resolves to a declared bound fact/function.
	loader, err := NewLoader("")
	testutil.FailErr(t, "NewLoader", err)
	loader.SetDeclaration(decl)
	policySet, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "LoadEffectivePolicy", err)
	parsedRefs := 0
	for _, rule := range policySet.All() {
		for _, ref := range RuleFactsReferenced(rule) {
			parsedRefs++
			if _, isFact := env.Facts[ref]; isFact {
				if len(bindings.FactBindings(ref)) == 0 {
					t.Errorf("rule %s references unbound fact %s", rule.ID, ref)
				}
				continue
			}
			if _, isFn := env.Functions[ref]; isFn {
				if len(bindings.FunctionBindings(ref)) == 0 {
					t.Errorf("rule %s references unbound function %s", rule.ID, ref)
				}
				continue
			}
			t.Errorf("rule %s references undeclared symbol %s", rule.ID, ref)
		}
	}
	if parsedRefs == 0 {
		t.Fatal("expected non-zero parsed rule references from shipped policy")
	}
}

func TestSessionRoleAbsenceVsZeroAndIsolation(t *testing.T) {
	decl := InstalledEngineDeclaration()
	loader, err := NewLoader("")
	testutil.FailErr(t, "NewLoader", err)
	loader.SetDeclaration(decl)

	compileRoleRule := func(id, expr string) *GuardPipeline {
		t.Helper()
		ruleYAML := fmt.Sprintf(`spec_version: "1.0"
id: %s
on: tool.pre_invoke
kind: policy
selector: {}
effect: block
requires_facts:
  - paintedwolf.session_role
when: '%s'
what: %s fired
`, id, expr, id)
		rule := compileTestRuleYAML(t, loader, id, ruleYAML)
		pipe := NewGuardPipeline(NewRuleSet([]*Rule{rule}), loader, NewCounterStore())
		pipe.EnableAnchor(AnchorToolPreInvoke)
		return pipe
	}

	emptyRolePipe := compileRoleRule("ROLE_EMPTY_RULE", `paintedwolf.session_role == ""`)
	coordRolePipe := compileRoleRule("ROLE_COORD_RULE", `paintedwolf.session_role == "coordinator"`)
	workerRolePipe := compileRoleRule("ROLE_WORKER_RULE", `paintedwolf.session_role == "worker"`)

	// 1. Absent role: Present is false and no source is invented, while evaluation
	// still observes the declaration's zero string default.
	gcAbsent := NewGuardContext()
	gcAbsent.Anchor = AnchorToolPreInvoke
	pubAbsent, _, err := publishOccurrence(gcAbsent, decl)
	testutil.FailErr(t, "publishOccurrence absent role", err)
	if pubAbsent.Present(KeySessionRole.Name) {
		t.Fatalf("absent session role must not be marked Present (source=%q)", pubAbsent.writtenBy[KeySessionRole.Name])
	}
	if src := pubAbsent.writtenBy[KeySessionRole.Name]; src != "" {
		t.Fatalf("absent session role invented source %q", src)
	}
	resEmpty, err := emptyRolePipe.EvaluateBlock(context.Background(), AnchorToolPreInvoke, gcAbsent)
	testutil.FailErr(t, "evaluate empty role rule on absent role", err)
	if resEmpty.Decision == nil || resEmpty.Decision.Rule != "ROLE_EMPTY_RULE" {
		t.Fatalf("absent role should default to empty string in evaluation, got %+v", resEmpty.Decision)
	}
	resCoordOnAbsent, err := coordRolePipe.EvaluateBlock(context.Background(), AnchorToolPreInvoke, gcAbsent)
	testutil.FailErr(t, "evaluate coord role rule on absent role", err)
	if resCoordOnAbsent.Decision != nil {
		t.Fatalf("absent role must not fire coordinator rule, got %+v", resCoordOnAbsent.Decision)
	}

	// 2. Diagnostic-only role cannot populate or spoof paintedwolf.session_role.
	gcDiagOnly := NewGuardContext()
	gcDiagOnly.Anchor = AnchorToolPreInvoke
	gcDiagOnly.ObservationData = map[string]any{"session_role": SessionRoleCoordinator}
	pubDiag, _, err := publishOccurrence(gcDiagOnly, decl)
	testutil.FailErr(t, "publishOccurrence diagnostic-only role", err)
	if pubDiag.Present(KeySessionRole.Name) {
		t.Fatalf("diagnostic-only session_role must not mark fact Present (source=%q)", pubDiag.writtenBy[KeySessionRole.Name])
	}
	resCoordDiag, err := coordRolePipe.EvaluateBlock(context.Background(), AnchorToolPreInvoke, gcDiagOnly)
	testutil.FailErr(t, "evaluate coord rule on diagnostic-only role", err)
	if resCoordDiag.Decision != nil {
		t.Fatalf("diagnostic-only session_role spoofed coordinator rule: %+v", resCoordDiag.Decision)
	}

	// 3. Invalid role fails closed during publication.
	gcInvalid := NewGuardContext()
	gcInvalid.Anchor = AnchorToolPreInvoke
	gcInvalid.SessionRoleObservation = newFixtureSessionRoleObservation("rogue")
	if _, _, err := publishOccurrence(gcInvalid, decl); err == nil {
		t.Fatal("invalid session role must fail closed during publication")
	}

	// 4. Real role marks Present with SessionRoleSourceSymbol and evaluates accurately.
	for _, tc := range []struct {
		role       string
		matchPipe  *GuardPipeline
		matchRule  string
		rejectPipe *GuardPipeline
	}{
		{SessionRoleCoordinator, coordRolePipe, "ROLE_COORD_RULE", workerRolePipe},
		{SessionRoleWorker, workerRolePipe, "ROLE_WORKER_RULE", coordRolePipe},
	} {
		gcReal := NewGuardContext()
		gcReal.Anchor = AnchorToolPreInvoke
		parent := ""
		if tc.role == SessionRoleWorker {
			parent = "parent"
		}
		gcReal.ObserveSessionRole("session", parent)
		pubReal, _, err := publishOccurrence(gcReal, decl)
		testutil.FailErr(t, "publishOccurrence "+tc.role, err)
		if !pubReal.Present(KeySessionRole.Name) {
			t.Fatalf("real role %q must mark %s Present", tc.role, KeySessionRole.Name)
		}
		const guardSource = SessionRoleSourceSymbol
		if src := pubReal.writtenBy[KeySessionRole.Name]; src != guardSource {
			t.Fatalf("real role %q source = %q, want %q", tc.role, src, guardSource)
		}
		resMatch, err := tc.matchPipe.EvaluateBlock(context.Background(), AnchorToolPreInvoke, gcReal)
		testutil.FailErr(t, "evaluate match rule for "+tc.role, err)
		if resMatch.Decision == nil || resMatch.Decision.Rule != tc.matchRule {
			t.Fatalf("real role %q did not fire %s: %+v", tc.role, tc.matchRule, resMatch.Decision)
		}
		resReject, err := tc.rejectPipe.EvaluateBlock(context.Background(), AnchorToolPreInvoke, gcReal)
		testutil.FailErr(t, "evaluate non-matching rule for "+tc.role, err)
		if resReject.Decision != nil {
			t.Fatalf("real role %q fired non-matching rule: %+v", tc.role, resReject.Decision)
		}
	}
}

func TestCoerceDiagnosticBoundaryValueIntegerWidthsAndRejection(t *testing.T) {
	t.Parallel()

	widthCases := []struct {
		name    string
		in      any
		wantStr string
		wantInt int64
	}{
		{name: "int", in: int(-42), wantStr: "-42", wantInt: -42},
		{name: "int8", in: int8(-8), wantStr: "-8", wantInt: -8},
		{name: "int16", in: int16(-16), wantStr: "-16", wantInt: -16},
		{name: "int32", in: int32(-32), wantStr: "-32", wantInt: -32},
		{name: "int64", in: int64(-64), wantStr: "-64", wantInt: -64},
		{name: "uint", in: uint(42), wantStr: "42", wantInt: 42},
		{name: "uint8", in: uint8(8), wantStr: "8", wantInt: 8},
		{name: "uint16", in: uint16(16), wantStr: "16", wantInt: 16},
		{name: "uint32", in: uint32(32), wantStr: "32", wantInt: 32},
		{name: "uint64", in: uint64(math.MaxInt64), wantStr: "9223372036854775807", wantInt: math.MaxInt64},
	}
	for _, tc := range widthCases {
		gotStr, ok := coerceDiagnosticBoundaryValue(oarcore.TypeString, tc.in)
		if !ok || gotStr != tc.wantStr {
			t.Errorf("TypeString(%s=%v) = (%#v, %v), want (%q, true)", tc.name, tc.in, gotStr, ok, tc.wantStr)
		}
		gotInt, ok := coerceDiagnosticBoundaryValue(oarcore.TypeInt, tc.in)
		if !ok || gotInt != tc.wantInt {
			t.Errorf("TypeInt(%s=%v) = (%#v, %v), want (%d, true)", tc.name, tc.in, gotInt, ok, tc.wantInt)
		}
	}

	// uint64 overflow above math.MaxInt64 is formatted losslessly for TypeString
	// and refused for TypeInt.
	overflowU64 := uint64(math.MaxInt64) + 1
	if gotStr, ok := coerceDiagnosticBoundaryValue(oarcore.TypeString, overflowU64); !ok || gotStr != "9223372036854775808" {
		t.Errorf("TypeString(MaxInt64+1) = (%#v, %v), want (9223372036854775808, true)", gotStr, ok)
	}
	if gotInt, ok := coerceDiagnosticBoundaryValue(oarcore.TypeInt, overflowU64); ok {
		t.Errorf("TypeInt(uint64 MaxInt64+1) unexpectedly accepted %#v", gotInt)
	}
	if gotInt, ok := coerceDiagnosticBoundaryValue(oarcore.TypeInt, uint64(math.MaxUint64)); ok {
		t.Errorf("TypeInt(MaxUint64) unexpectedly accepted %#v", gotInt)
	}
	if strconv.IntSize == 64 {
		if gotInt, ok := coerceDiagnosticBoundaryValue(oarcore.TypeInt, uint(overflowU64)); ok {
			t.Errorf("TypeInt(uint MaxInt64+1) unexpectedly accepted %#v", gotInt)
		}
	}

	// Strict rejection of non-string nonscalar inputs and floats for TypeString.
	for _, bad := range []any{
		float64(1.5),
		float64(2),
		float32(2),
		true,
		[]string{"a"},
		[]any{"a", 1},
		map[string]any{"k": "v"},
		struct{ X int }{X: 1},
	} {
		if got, ok := coerceDiagnosticBoundaryValue(oarcore.TypeString, bad); ok {
			t.Errorf("TypeString(%T=%#v) unexpectedly accepted %#v", bad, bad, got)
		}
	}
}

func TestCompatibilityOnlyFactsCannotSupplyControlDecisions(t *testing.T) {
	decl := InstalledEngineDeclaration()
	env, err := decl.Environment()
	testutil.FailErr(t, "Environment", err)

	compatFacts := []struct {
		full string
		bare string
	}{
		{full: "paintedwolf.hunk_count", bare: "hunk_count"},
		{full: "paintedwolf.pending_count", bare: "pending_count"},
		{full: "paintedwolf.tool_loops_used", bare: "tool_loops_used"},
	}

	// Verify installed declarations preserve string type, diagnostic-only
	// classification, compatibility_only marker, and diagnostic binding authority.
	declByName := map[string]HostFactDecl{}
	for _, f := range decl.HostFacts {
		declByName[f.Name] = f
	}
	bindings, err := decl.HostBindingSet()
	testutil.FailErr(t, "HostBindingSet", err)
	loader, err := NewLoader("")
	testutil.FailErr(t, "NewLoader", err)
	loader.SetDeclaration(decl)

	_, sortedAnchors := declaredEnvironmentAnchors(env)
	localAnchor := sortedAnchors[0]
	onAnchor := decl.CoreAnchorFor(localAnchor)
	if onAnchor == "" {
		onAnchor = localAnchor
	}

	pub, err := bindings.NewPublisher(EvaluationContext{Anchor: localAnchor})
	testutil.FailErr(t, "NewPublisher", err)

	for _, tc := range compatFacts {
		d, ok := declByName[tc.full]
		if !ok {
			t.Fatalf("missing host fact %s in installed declaration", tc.full)
		}
		if d.Type != "string" || !d.Diagnostic || !d.CompatibilityOnly {
			t.Fatalf("%s = {type:%q diag:%v compat:%v}, want string/true/true", tc.full, d.Type, d.Diagnostic, d.CompatibilityOnly)
		}
		regs := bindings.FactBindings(tc.full)
		if len(regs) == 0 {
			t.Fatalf("binding(%s) missing", tc.full)
		}
		for _, reg := range regs {
			if reg.Authority != AuthorityDiagnostic || reg.Source.Kind != SourceDiagnostic || reg.Absence != AbsenceZeroDefault {
				t.Fatalf("binding(%s) = %+v, want diagnostic/zero-default", tc.full, reg)
			}
		}

		// Authoritative control sources cannot publish compatibility-only facts.
		key := NewFactKey[string](tc.full, oarcore.TypeString)
		for _, sym := range []string{SessionSourceSymbol, InvocationSourceSymbol, CredentialSourceSymbol} {
			sp, srcErr := pub.ForSource(sym)
			testutil.FailErr(t, "ForSource "+sym, srcErr)
			if err := PublishFact(sp, key, "7"); err == nil {
				t.Fatalf("authoritative source %s unexpectedly published compatibility-only fact %s", sym, tc.full)
			}
		}

		// Default/absence semantics: an ordinary occurrence leaves compatibility-only
		// facts absent so a blocking control rule cannot fire on them.
		ruleID := "COMPAT_BLOCK_" + strings.ToUpper(tc.bare)
		ruleYAML := fmt.Sprintf(`spec_version: "1.0"
id: %s
on: %s
kind: policy
selector: {}
effect: block
requires_facts:
  - %s
when: '%s == "7"'
what: compatibility-only fact must not gate control
`, ruleID, onAnchor, tc.full, tc.full)
		rule := compileTestRuleYAML(t, loader, ruleID, ruleYAML)
		pipe := NewGuardPipeline(NewRuleSet([]*Rule{rule}), loader, NewCounterStore())
		pipe.EnableAnchor(localAnchor)

		gc := NewGuardContext()
		gc.Anchor = localAnchor
		res, evalErr := pipe.EvaluateBlock(context.Background(), localAnchor, gc)
		testutil.FailErr(t, "EvaluateBlock "+tc.full, evalErr)
		if res.Decision != nil {
			t.Fatalf("%s unexpectedly supplied a blocking control decision: %+v", tc.full, res.Decision)
		}
	}

	// EngineDeclaration rejects compatibility_only without diagnostic: true.
	invalidDecl := &EngineDeclaration{
		ProfileMap: decl.ProfileMap,
		Host:       decl.Host,
		Profiles:   decl.Profiles,
		Detectors:  decl.Detectors,
		HostFacts: []HostFactDecl{
			{Name: "paintedwolf.bad_compat", Type: "string", CompatibilityOnly: true},
		},
	}
	if _, err := invalidDecl.Environment(); err == nil {
		t.Fatal("Environment accepted compatibility_only without diagnostic: true")
	}
}

func TestCoerceDiagnosticBoundaryValueIntegerWidthsAndRejection(t *testing.T) {
	t.Parallel()

	widthCases := []struct {
		name    string
		in      any
		wantStr string
		wantInt int64
	}{
		{name: "int", in: int(-42), wantStr: "-42", wantInt: -42},
		{name: "int8", in: int8(-8), wantStr: "-8", wantInt: -8},
		{name: "int16", in: int16(-16), wantStr: "-16", wantInt: -16},
		{name: "int32", in: int32(-32), wantStr: "-32", wantInt: -32},
		{name: "int64", in: int64(-64), wantStr: "-64", wantInt: -64},
		{name: "uint", in: uint(42), wantStr: "42", wantInt: 42},
		{name: "uint8", in: uint8(8), wantStr: "8", wantInt: 8},
		{name: "uint16", in: uint16(16), wantStr: "16", wantInt: 16},
		{name: "uint32", in: uint32(32), wantStr: "32", wantInt: 32},
		{name: "uint64", in: uint64(math.MaxInt64), wantStr: "9223372036854775807", wantInt: math.MaxInt64},
	}
	for _, tc := range widthCases {
		gotStr, ok := coerceDiagnosticBoundaryValue(oarcore.TypeString, tc.in)
		if !ok || gotStr != tc.wantStr {
			t.Errorf("TypeString(%s=%v) = (%#v, %v), want (%q, true)", tc.name, tc.in, gotStr, ok, tc.wantStr)
		}
		gotInt, ok := coerceDiagnosticBoundaryValue(oarcore.TypeInt, tc.in)
		if !ok || gotInt != tc.wantInt {
			t.Errorf("TypeInt(%s=%v) = (%#v, %v), want (%d, true)", tc.name, tc.in, gotInt, ok, tc.wantInt)
		}
	}

	// uint64 overflow above math.MaxInt64 is formatted losslessly for TypeString
	// and refused for TypeInt.
	overflowU64 := uint64(math.MaxInt64) + 1
	if gotStr, ok := coerceDiagnosticBoundaryValue(oarcore.TypeString, overflowU64); !ok || gotStr != "9223372036854775808" {
		t.Errorf("TypeString(MaxInt64+1) = (%#v, %v), want (9223372036854775808, true)", gotStr, ok)
	}
	if gotInt, ok := coerceDiagnosticBoundaryValue(oarcore.TypeInt, overflowU64); ok {
		t.Errorf("TypeInt(uint64 MaxInt64+1) unexpectedly accepted %#v", gotInt)
	}
	if gotInt, ok := coerceDiagnosticBoundaryValue(oarcore.TypeInt, uint64(math.MaxUint64)); ok {
		t.Errorf("TypeInt(MaxUint64) unexpectedly accepted %#v", gotInt)
	}
	if strconv.IntSize == 64 {
		if gotInt, ok := coerceDiagnosticBoundaryValue(oarcore.TypeInt, uint(overflowU64)); ok {
			t.Errorf("TypeInt(uint MaxInt64+1) unexpectedly accepted %#v", gotInt)
		}
	}

	// Strict rejection of non-string nonscalar inputs and floats for TypeString.
	for _, bad := range []any{
		float64(1.5),
		float64(2),
		float32(2),
		true,
		[]string{"a"},
		[]any{"a", 1},
		map[string]any{"k": "v"},
		struct{ X int }{X: 1},
	} {
		if got, ok := coerceDiagnosticBoundaryValue(oarcore.TypeString, bad); ok {
			t.Errorf("TypeString(%T=%#v) unexpectedly accepted %#v", bad, bad, got)
		}
	}
}

func TestCompatibilityOnlyFactsCannotSupplyControlDecisions(t *testing.T) {
	decl := InstalledEngineDeclaration()
	env, err := decl.Environment()
	testutil.FailErr(t, "Environment", err)

	compatFacts := []struct {
		full string
		bare string
	}{
		{full: "paintedwolf.hunk_count", bare: "hunk_count"},
		{full: "paintedwolf.pending_count", bare: "pending_count"},
		{full: "paintedwolf.tool_loops_used", bare: "tool_loops_used"},
	}

	// Verify installed declarations preserve string type, diagnostic-only
	// classification, compatibility_only marker, and diagnostic binding authority.
	declByName := map[string]HostFactDecl{}
	for _, f := range decl.HostFacts {
		declByName[f.Name] = f
	}
	bindings, err := decl.HostBindingSet()
	testutil.FailErr(t, "HostBindingSet", err)
	loader, err := NewLoader("")
	testutil.FailErr(t, "NewLoader", err)
	loader.SetDeclaration(decl)

	_, sortedAnchors := declaredEnvironmentAnchors(env)
	localAnchor := sortedAnchors[0]
	onAnchor := decl.CoreAnchorFor(localAnchor)
	if onAnchor == "" {
		onAnchor = localAnchor
	}

	pub, err := bindings.NewPublisher(EvaluationContext{Anchor: localAnchor})
	testutil.FailErr(t, "NewPublisher", err)

	for _, tc := range compatFacts {
		d, ok := declByName[tc.full]
		if !ok {
			t.Fatalf("missing host fact %s in installed declaration", tc.full)
		}
		if d.Type != "string" || !d.Diagnostic || !d.CompatibilityOnly {
			t.Fatalf("%s = {type:%q diag:%v compat:%v}, want string/true/true", tc.full, d.Type, d.Diagnostic, d.CompatibilityOnly)
		}
		regs := bindings.FactBindings(tc.full)
		if len(regs) == 0 {
			t.Fatalf("binding(%s) missing", tc.full)
		}
		for _, reg := range regs {
			if reg.Authority != AuthorityDiagnostic || reg.Source.Kind != SourceDiagnostic || reg.Absence != AbsenceZeroDefault {
				t.Fatalf("binding(%s) = %+v, want diagnostic/zero-default", tc.full, reg)
			}
		}

		// Authoritative control sources cannot publish compatibility-only facts.
		key := NewFactKey[string](tc.full, oarcore.TypeString)
		for _, sym := range []string{SessionSourceSymbol, InvocationSourceSymbol, CredentialSourceSymbol} {
			sp, srcErr := pub.ForSource(sym)
			testutil.FailErr(t, "ForSource "+sym, srcErr)
			if err := PublishFact(sp, key, "7"); err == nil {
				t.Fatalf("authoritative source %s unexpectedly published compatibility-only fact %s", sym, tc.full)
			}
		}

		// Default/absence semantics: an ordinary occurrence leaves compatibility-only
		// facts absent so a blocking control rule cannot fire on them.
		ruleID := "COMPAT_BLOCK_" + strings.ToUpper(tc.bare)
		ruleYAML := fmt.Sprintf(`spec_version: "1.0"
id: %s
on: %s
kind: policy
selector: {}
effect: block
requires_facts:
  - %s
when: '%s == "7"'
what: compatibility-only fact must not gate control
`, ruleID, onAnchor, tc.full, tc.full)
		rule := compileTestRuleYAML(t, loader, ruleID, ruleYAML)
		pipe := NewGuardPipeline(NewRuleSet([]*Rule{rule}), loader, NewCounterStore())
		pipe.EnableAnchor(localAnchor)

		gc := NewGuardContext()
		gc.Anchor = localAnchor
		res, evalErr := pipe.EvaluateBlock(context.Background(), localAnchor, gc)
		testutil.FailErr(t, "EvaluateBlock "+tc.full, evalErr)
		if res.Decision != nil {
			t.Fatalf("%s unexpectedly supplied a blocking control decision: %+v", tc.full, res.Decision)
		}
	}

	// EngineDeclaration rejects compatibility_only without diagnostic: true.
	invalidDecl := &EngineDeclaration{
		ProfileMap: decl.ProfileMap,
		Host:       decl.Host,
		Profiles:   decl.Profiles,
		Detectors:  decl.Detectors,
		HostFacts: []HostFactDecl{
			{Name: "paintedwolf.bad_compat", Type: "string", CompatibilityOnly: true},
		},
	}
	if _, err := invalidDecl.Environment(); err == nil {
		t.Fatal("Environment accepted compatibility_only without diagnostic: true")
	}
}
