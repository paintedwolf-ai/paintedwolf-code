package oar

import (
	"context"
	"fmt"
	"slices"
	"testing"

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
			credPub, err := pub.ForSource(CredentialSourceSymbol)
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
		sp, err := pubPre.ForSource(sym)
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
