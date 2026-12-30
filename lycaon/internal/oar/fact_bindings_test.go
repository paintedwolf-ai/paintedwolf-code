package oar

import (
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/hostfact"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/policycode/policycodetest"
	"github.com/lycaon/lycaon/internal/workflow/review/reviewdetails"
	"gopkg.in/yaml.v3"
)

func customConformanceDeclaration(t *testing.T) *EngineDeclaration {
	t.Helper()
	decl := &EngineDeclaration{
		Host: "acme",
		ProfileMap: AnchorProfileMap{
			Version: "1.0",
			Core: map[string]string{
				CoreAnchorToolPreInvoke:  "acme.pre",
				CoreAnchorToolPostInvoke: "acme.post",
			},
			Unsupported: []string{
				CoreAnchorToolHandler,
				CoreAnchorAgentPostTurn,
				CoreAnchorAgentFinalize,
				CoreAnchorModelInput,
				CoreAnchorModelOutput,
				CoreAnchorModelToolResult,
			},
		},
		HostAnchors:        []string{"acme.rejected"},
		Profiles:           []string{},
		Window:             4,
		Detectors:          []string{},
		ExpressionNodesMax: 64,
		HostFacts: []HostFactDecl{
			{Name: "acme.flag", Type: "bool"},
			{Name: "acme.note", Type: "string"},
			{Name: "acme.lookup", Type: "(string) -> int"},
		},
	}
	if _, err := decl.Environment(); err != nil {
		t.Fatalf("custom conformance declaration invalid: %v", err)
	}
	return decl
}

func completeCustomBindings(env *oarcore.Environment) []BindingRegistration {
	regs := make([]BindingRegistration, 0, len(env.Facts)+len(env.Functions))
	for name, f := range env.Facts {
		regs = append(regs, BindingRegistration{
			Kind:          BindingKindFact,
			Name:          name,
			FactType:      f.Type,
			Source:        FactSource{Symbol: "acme.test." + name, Kind: SourceTypedEvent},
			Applicability: FactApplicability{AllApplicableAnchors: true},
			Capture:       CaptureOccurrence,
			Absence:       AbsenceZeroDefault,
			Authority:     AuthorityAuthoritative,
		})
	}
	for name, fn := range env.Functions {
		sig := fn.Sig
		regs = append(regs, BindingRegistration{
			Kind:          BindingKindFunction,
			Name:          name,
			FunctionSig:   sig,
			Source:        FactSource{Symbol: "acme.test." + name, Kind: SourcePureDerivation},
			Applicability: FactApplicability{AllApplicableAnchors: true},
			Capture:       CaptureFunction,
			Absence:       AbsenceZeroDefault,
			Authority:     AuthorityAuthoritative,
			Function: func(_ EvaluationContext, arg any) (any, error) {
				if s, ok := arg.(string); ok {
					return int64(len(s)), nil
				}
				return int64(0), nil
			},
		})
	}
	return regs
}

func TestBindingAssemblyRejectsMissingAndUncoveredContexts(t *testing.T) {
	t.Parallel()
	decl := customConformanceDeclaration(t)
	env, err := decl.Environment()
	if err != nil {
		t.Fatalf("resolve custom env: %v", err)
	}

	t.Run("closed_contract_accepts_complete_custom_environment", func(t *testing.T) {
		t.Parallel()
		bindings, err := AssembleBindings(env, completeCustomBindings(env), AssemblyOptions{RequireComplete: true})
		if err != nil {
			t.Fatalf("complete custom binding assembly failed: %v", err)
		}
		got, err := bindings.CallFunction("acme.lookup", EvaluationContext{Anchor: "acme.pre"}, "hello")
		if err != nil || got != int64(5) {
			t.Fatalf("CallFunction(acme.lookup) = (%v, %v), want (5, nil)", got, err)
		}
	})

	t.Run("rejects_missing_fact_in_closed_mode", func(t *testing.T) {
		t.Parallel()
		regs := completeCustomBindings(env)
		filtered := make([]BindingRegistration, 0, len(regs)-1)
		for _, r := range regs {
			if r.Name != "acme.flag" {
				filtered = append(filtered, r)
			}
		}
		set, err := AssembleBindings(env, filtered, AssemblyOptions{RequireComplete: true})
		if err == nil || set != nil {
			t.Fatalf("expected missing binding rejection for acme.flag, got set=%v err=%v", set != nil, err)
		}
	})

	t.Run("rejects_missing_function_in_closed_mode", func(t *testing.T) {
		t.Parallel()
		regs := completeCustomBindings(env)
		filtered := make([]BindingRegistration, 0, len(regs)-1)
		for _, r := range regs {
			if r.Name != "acme.lookup" {
				filtered = append(filtered, r)
			}
		}
		set, err := AssembleBindings(env, filtered, AssemblyOptions{RequireComplete: true})
		if err == nil || set != nil {
			t.Fatalf("expected missing binding rejection for acme.lookup, got set=%v err=%v", set != nil, err)
		}
	})

	t.Run("rejects_uncovered_applicable_anchor", func(t *testing.T) {
		t.Parallel()
		regs := completeCustomBindings(env)
		for i := range regs {
			if regs[i].Name == "acme.note" {
				regs[i].Applicability = FactApplicability{Anchors: []string{"acme.pre"}}
			}
		}
		set, err := AssembleBindings(env, regs, AssemblyOptions{RequireComplete: true})
		if err == nil || set != nil {
			t.Fatalf("expected uncovered anchor rejection for acme.note, got set=%v err=%v", set != nil, err)
		}
	})

	t.Run("routes_each_role_and_rejects_incomplete_bindings", func(t *testing.T) {
		t.Parallel()
		roles := hostfact.AllRoles()
		if len(roles) == 0 {
			t.Fatal("no session roles")
		}
		bind := func(assigned []string) (*BindingSet, error) {
			var regs []BindingRegistration
			for _, reg := range completeCustomBindings(env) {
				if reg.Name != "acme.lookup" {
					regs = append(regs, reg)
					continue
				}
				for i, role := range assigned {
					reg.Applicability.SessionRoles = []string{role}
					reg.Function = func(EvaluationContext, any) (any, error) {
						return int64(i + 1), nil
					}
					regs = append(regs, reg)
				}
			}
			return AssembleBindings(env, regs, AssemblyOptions{RequireComplete: true})
		}
		set, err := bind(roles)
		if err != nil {
			t.Fatalf("complete role coverage rejected: %v", err)
		}
		served := make(map[string]bool)
		for i, role := range roles {
			ctx := EvaluationContext{Anchor: "acme.pre", SessionRole: role}
			if got, err := set.CallFunction("acme.lookup", ctx, "input"); err != nil || got != int64(i+1) {
				t.Fatalf("role %q selected %v, %v", role, got, err)
			}
			served[role] = true
		}
		if !hostfact.RolesCoverAll(served) {
			t.Fatal("all roles served but coverage incomplete")
		}
		for i, role := range roles {
			served[role] = false
			if hostfact.RolesCoverAll(served) {
				t.Errorf("inactive role %q counted as served", role)
			}
			served[role] = true
			partial := slices.Concat(roles[:i], roles[i+1:])
			if got, err := bind(partial); err == nil || got != nil {
				t.Errorf("assembled without %q", role)
			}
		}
		const unknown = "undeclared-role"
		if got, err := bind(append(roles, unknown)); err == nil || got != nil {
			t.Error("assembled a binding for an undeclared role")
		}
		ctx := EvaluationContext{Anchor: "acme.pre", SessionRole: unknown}
		if _, err := set.CallFunction("acme.lookup", ctx, "input"); err == nil {
			t.Error("undeclared role selected a binding")
		}
	})
}

func TestBindingAssemblyRejectsOverlapExtraAndTypeMismatches(t *testing.T) {
	t.Parallel()
	decl := customConformanceDeclaration(t)
	env, err := decl.Environment()
	if err != nil {
		t.Fatalf("resolve custom env: %v", err)
	}

	t.Run("rejects_duplicate_and_overlapping_bindings", func(t *testing.T) {
		t.Parallel()
		key := NewFactKey[string]("acme.note", oarcore.TypeString)
		regA := ScalarBinding(key, FactSource{Symbol: "acme.a", Kind: SourceTypedEvent},
			FactApplicability{Anchors: []string{"acme.pre", "acme.post"}}, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative)
		regB := ScalarBinding(key, FactSource{Symbol: "acme.b", Kind: SourceTypedEvent},
			FactApplicability{Anchors: []string{"acme.post"}}, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative)
		set, err := AssembleBindings(env, []BindingRegistration{regA, regB}, AssemblyOptions{RequireComplete: false})
		if err == nil || set != nil {
			t.Fatalf("expected overlapping applicability rejection, got set=%v err=%v", set != nil, err)
		}
	})

	t.Run("accepts_disjoint_event_kinds_for_same_fact_and_anchor", func(t *testing.T) {
		t.Parallel()
		key := NewFactKey[string]("acme.note", oarcore.TypeString)
		regA := ScalarBinding(key, FactSource{Symbol: "acme.eventA", Kind: SourceTypedEvent},
			FactApplicability{Anchors: []string{"acme.rejected"}, EventKinds: []string{"ev_a"}}, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative)
		regB := ScalarBinding(key, FactSource{Symbol: "acme.eventB", Kind: SourceTypedEvent},
			FactApplicability{Anchors: []string{"acme.rejected"}, EventKinds: []string{"ev_b"}}, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative)
		set, err := AssembleBindings(env, []BindingRegistration{regA, regB}, AssemblyOptions{RequireComplete: false})
		if err != nil {
			t.Fatalf("disjoint event kinds should assemble cleanly: %v", err)
		}
		pubA, err := set.NewPublisher(EvaluationContext{Anchor: "acme.rejected", EventKind: "ev_a"})
		if err != nil {
			t.Fatalf("NewPublisher(ev_a): %v", err)
		}
		srcA, err := pubA.forSource("acme.eventA")
		if err != nil {
			t.Fatalf("ForSource(acme.eventA): %v", err)
		}
		if err := PublishFact(srcA, key, "from-a"); err != nil {
			t.Fatalf("PublishFact(ev_a): %v", err)
		}
		pubWrong, err := set.NewPublisher(EvaluationContext{Anchor: "acme.rejected", EventKind: "ev_other"})
		if err != nil {
			t.Fatalf("NewPublisher(ev_other): %v", err)
		}
		srcWrong, err := pubWrong.forSource("acme.eventA")
		if err != nil {
			t.Fatalf("ForSource(acme.eventA): %v", err)
		}
		if err := PublishFact(srcWrong, key, "wrong"); err == nil {
			t.Fatal("expected wrong-context rejection for ev_other, got nil")
		}
		if pubWrong.Present(key.Name) {
			t.Fatalf("rejected wrong-context write must not publish %s", key.Name)
		}
	})

	t.Run("rejects_extra_undeclared_fact_and_anchor", func(t *testing.T) {
		t.Parallel()
		extraKey := NewFactKey[string]("acme.undeclared", oarcore.TypeString)
		set, err := AssembleBindings(env, []BindingRegistration{
			ScalarBinding(extraKey, FactSource{Symbol: "acme.extra", Kind: SourceTypedEvent},
				FactApplicability{AllApplicableAnchors: true}, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		}, AssemblyOptions{RequireComplete: false})
		if err == nil || set != nil {
			t.Fatalf("expected undeclared fact rejection, got set=%v err=%v", set != nil, err)
		}

		validKey := NewFactKey[string]("acme.note", oarcore.TypeString)
		set, err = AssembleBindings(env, []BindingRegistration{
			ScalarBinding(validKey, FactSource{Symbol: "acme.bad_anchor", Kind: SourceTypedEvent},
				FactApplicability{Anchors: []string{"acme.not_declared"}}, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		}, AssemblyOptions{RequireComplete: false})
		if err == nil || set != nil {
			t.Fatalf("expected undeclared anchor rejection, got set=%v err=%v", set != nil, err)
		}
	})

	t.Run("rejects_type_and_signature_mismatches", func(t *testing.T) {
		t.Parallel()
		wrongTypeKey := NewFactKey[int]("acme.note", oarcore.TypeInt)
		set, err := AssembleBindings(env, []BindingRegistration{
			ScalarBinding(wrongTypeKey, FactSource{Symbol: "acme.bad_type", Kind: SourceTypedEvent},
				FactApplicability{AllApplicableAnchors: true}, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		}, AssemblyOptions{RequireComplete: false})
		if err == nil || set != nil {
			t.Fatalf("expected type mismatch rejection, got set=%v err=%v", set != nil, err)
		}

		wrongFnKey := NewFunctionKey[string, bool]("acme.lookup", oarcore.FunctionSig{Arg: oarcore.TypeString, Ret: oarcore.TypeBool})
		set, err = AssembleBindings(env, []BindingRegistration{
			CallableBinding(wrongFnKey, FactSource{Symbol: "acme.bad_sig", Kind: SourcePureDerivation},
				FactApplicability{AllApplicableAnchors: true}, AbsenceZeroDefault, AuthorityAuthoritative,
				func(EvaluationContext, string) (bool, error) { return true, nil }),
		}, AssemblyOptions{RequireComplete: false})
		if err == nil || set != nil {
			t.Fatalf("expected signature mismatch rejection, got set=%v err=%v", set != nil, err)
		}
	})
}

func TestFactPublisherSourceImpersonationAuthorityPresenceAndWrongContext(t *testing.T) {
	t.Parallel()
	decl := customConformanceDeclaration(t)
	env, err := decl.Environment()
	if err != nil {
		t.Fatalf("env: %v", err)
	}
	flagKey := NewFactKey[bool]("acme.flag", oarcore.TypeBool)
	noteKey := NewFactKey[string]("acme.note", oarcore.TypeString)
	counterKey := NewFactKey[int64]("fire_count", oarcore.TypeInt)
	set, err := AssembleBindings(env, []BindingRegistration{
		ScalarBinding(flagKey, FactSource{Symbol: "acme.flag_src", Kind: SourceTypedEvent},
			FactApplicability{Anchors: []string{"acme.pre"}}, CaptureOccurrence, AbsenceExplicitZeroDistinct, AuthorityAuthoritative),
		ScalarBinding(noteKey, FactSource{Symbol: "acme.note_src", Kind: SourceTypedEvent},
			FactApplicability{Anchors: []string{"acme.rejected"}}, CaptureOccurrence, AbsenceRequired, AuthorityAuthoritative),
		ScalarBinding(counterKey, FactSource{Symbol: "acme.counter_src", Kind: SourceEngineCounter},
			FactApplicability{AllApplicableAnchors: true}, CaptureEngineCounter, AbsenceZeroDefault, AuthorityEngine),
	}, AssemblyOptions{RequireComplete: false})
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}

	pubPre, err := set.NewPublisher(EvaluationContext{Anchor: "acme.pre"})
	if err != nil {
		t.Fatalf("NewPublisher(acme.pre): %v", err)
	}
	if src, err := pubPre.forSource("acme.unregistered_source"); err == nil || src != nil {
		t.Fatalf("expected unregistered source rejection, got src=%v err=%v", src != nil, err)
	}
	flagSrc, err := pubPre.forSource("acme.flag_src")
	if err != nil {
		t.Fatalf("ForSource(acme.flag_src): %v", err)
	}
	noteSrcPre, err := pubPre.forSource("acme.note_src")
	if err != nil {
		t.Fatalf("ForSource(acme.note_src): %v", err)
	}
	// Source impersonation: acme.note_src cannot publish acme.flag (bound to acme.flag_src).
	if err := PublishFact(noteSrcPre, flagKey, true); err == nil {
		t.Fatal("expected source impersonation rejection, got nil")
	}
	if pubPre.Present(flagKey.Name) {
		t.Fatalf("impersonated write must not publish %s", flagKey.Name)
	}
	// Wrong-context write at acme.pre for acme.note (bound only to acme.rejected) fails.
	if err := PublishFact(noteSrcPre, noteKey, "wrong-anchor"); err == nil {
		t.Fatal("expected wrong-context rejection, got nil")
	}
	if pubPre.Present(noteKey.Name) {
		t.Fatalf("wrong-context write must not publish %s", noteKey.Name)
	}

	// Absence vs explicit zero distinction.
	if pubPre.Present(flagKey.Name) {
		t.Fatal("acme.flag should not be present before write")
	}
	if err := PublishFact(flagSrc, flagKey, false); err != nil {
		t.Fatalf("PublishFact(false): %v", err)
	}
	if !pubPre.Present(flagKey.Name) {
		t.Fatal("acme.flag should be marked present after explicit false write")
	}

	// Authority precedence: lower-authority write cannot override authoritative; conflicting same-authority fails.
	pubRej, err := set.NewPublisher(EvaluationContext{Anchor: "acme.rejected"})
	if err != nil {
		t.Fatalf("NewPublisher(acme.rejected): %v", err)
	}
	if err := pubRej.ValidateRequired(); err == nil {
		t.Fatal("expected required fact rejection before write, got nil")
	}
	if err := pubRej.recordWrite(noteKey.Name, "diag-low", AuthorityDiagnostic, "diag.metadata"); err != nil {
		t.Fatalf("diagnostic recordWrite failed: %v", err)
	}
	noteSrcRej, err := pubRej.forSource("acme.note_src")
	if err != nil {
		t.Fatalf("ForSource(acme.note_src): %v", err)
	}
	if err := PublishFact(noteSrcRej, noteKey, "auth-real"); err != nil {
		t.Fatalf("authoritative override failed: %v", err)
	}
	if err := pubRej.ValidateRequired(); err != nil {
		t.Fatalf("ValidateRequired after publishing required fact: %v", err)
	}
	if err := pubRej.recordWrite(noteKey.Name, "diag-spoof", AuthorityDiagnostic, "diag.spoof"); err != nil {
		t.Fatalf("lower-authority write should be ignored without error, got %v", err)
	}
	got, ok := pubRej.Project()[noteKey.Name].(string)
	if !ok || got != "auth-real" {
		t.Fatalf("authoritative value was overwritten: got %q, want %q", got, "auth-real")
	}
	if err := pubRej.recordWrite(noteKey.Name, "conflict", AuthorityAuthoritative, "other.src"); err == nil {
		t.Fatal("expected conflicting same-authority write rejection, got nil")
	}
	if afterConflict, _ := pubRej.Project()[noteKey.Name].(string); afterConflict != "auth-real" {
		t.Fatalf("conflicting write mutated authoritative value: got %q, want %q", afterConflict, "auth-real")
	}
}

func TestInstalledHostBindingsRealCallablesAndOmissionFailures(t *testing.T) {
	t.Parallel()
	installed := InstalledEngineDeclaration()
	if installed == nil {
		t.Fatal("InstalledEngineDeclaration returned nil")
	}
	env, err := installed.Environment()
	if err != nil {
		t.Fatalf("installed.Environment(): %v", err)
	}
	bindings, err := HostBindings(installed)
	if err != nil {
		t.Fatalf("HostBindings(installed): %v", err)
	}

	// Verify real nonzero input-dependent observation function calls (never placeholder zeros).
	gc := NewGuardContext()
	gc.Anchor = AnchorToolPreInvoke
	gc.Invocation.ToolArgs = map[string]any{
		"path":    "/workspace/alpha.go",
		"limit":   int64(42),
		"dry_run": true,
	}
	gc.MCP.MCPFields = map[string]any{
		"ok":    true,
		"count": int64(7),
	}
	evalCtx := EvaluationContext{
		Anchor: AnchorToolPreInvoke,
		Guard:  gc,
		CounterReader: func(ruleID string, kind CounterKind) int64 {
			if ruleID == "RULE_ALPHA" && kind == CounterFire {
				return 3
			}
			if ruleID == "RULE_ALPHA" && kind == CounterBreaker {
				return 2
			}
			return 0
		},
	}

	if got, err := bindings.CallFunction("fire_count_of", evalCtx, "RULE_ALPHA"); err != nil || got != int64(3) {
		t.Fatalf("fire_count_of(RULE_ALPHA) = (%v, %v), want (3, nil)", got, err)
	}
	if got, err := bindings.CallFunction("breaker_count_of", evalCtx, "RULE_ALPHA"); err != nil || got != int64(2) {
		t.Fatalf("breaker_count_of(RULE_ALPHA) = (%v, %v), want (2, nil)", got, err)
	}
	if got, err := bindings.CallFunction("paintedwolf.tool_arg_string", evalCtx, "path"); err != nil || got != "/workspace/alpha.go" {
		t.Fatalf("tool_arg_string(path) = (%v, %v), want (/workspace/alpha.go, nil)", got, err)
	}
	if got, err := bindings.CallFunction("paintedwolf.tool_arg_int", evalCtx, "limit"); err != nil || got != int64(42) {
		t.Fatalf("tool_arg_int(limit) = (%v, %v), want (42, nil)", got, err)
	}
	if got, err := bindings.CallFunction("paintedwolf.tool_arg_bool", evalCtx, "dry_run"); err != nil || got != true {
		t.Fatalf("tool_arg_bool(dry_run) = (%v, %v), want (true, nil)", got, err)
	}
	if got, err := bindings.CallFunction("mcp_field_bool", evalCtx, "ok"); err != nil || got != true {
		t.Fatalf("mcp_field_bool(ok) = (%v, %v), want (true, nil)", got, err)
	}
	if got, err := bindings.CallFunction("mcp_field_int", evalCtx, "count"); err != nil || got != int64(7) {
		t.Fatalf("mcp_field_int(count) = (%v, %v), want (7, nil)", got, err)
	}

	// Prove removing an actual registration from EACH migrated domain fails startup assembly
	// (because required targets derive independently from decl + env, never from regs).
	fullRegs, err := buildHostBindingRegistrations(installed, env)
	if err != nil {
		t.Fatalf("buildHostBindingRegistrations: %v", err)
	}
	omissions := []struct {
		domain string
		name   string
	}{
		{"engine_counter", "fire_count"},
		{"occurrence_identity", "paintedwolf.anchor"},
		{"review_detail", "paintedwolf.review_reason"},
		{"host_callable", "paintedwolf.tool_arg_string"},
		{"mcp_callable", "mcp_field_int"},
	}
	for _, tc := range omissions {
		t.Run("omitted_"+tc.domain, func(t *testing.T) {
			t.Parallel()
			pruned := make([]BindingRegistration, 0, len(fullRegs)-1)
			for _, r := range fullRegs {
				if r.Name != tc.name {
					pruned = append(pruned, r)
				}
			}
			if len(pruned) != len(fullRegs)-1 {
				t.Fatalf("expected to prune exactly one registration for %s", tc.name)
			}
			set, err := assembleHostBindings(installed, env, pruned)
			if err == nil || set != nil {
				t.Fatalf("omitting %s (%s) must fail assembly with nil set, got set=%v err=%v", tc.domain, tc.name, set != nil, err)
			}
		})
	}

	// Generic ObservationData and Published cannot bypass reserved migrated review facts.
	gcSpoof := NewGuardContext()
	gcSpoof.Anchor = AnchorToolRejected
	gcSpoof.ObservationData = map[string]any{"review_reason": "spoofed_from_obs"}
	gcSpoof.Published["paintedwolf.review_reason"] = "spoofed_from_published"
	actSpoof, err := activationWithDeclaration(gcSpoof, installed)
	if err != nil {
		t.Fatalf("activationWithDeclaration(spoof without ReviewObservation): %v", err)
	}
	if v, exists := actSpoof["paintedwolf.review_reason"]; exists && v != "" {
		t.Fatalf("generic ObservationData/Published leaked into paintedwolf.review_reason: %v", v)
	}

	// Authoritative ReviewObservation at tool.rejected publishes cleanly and beats conflicting Published/ObservationData.
	gcAuth := NewGuardContext()
	gcAuth.Anchor = AnchorToolRejected
	gcAuth.ObservationData = map[string]any{"review_reason": "spoofed_obs"}
	gcAuth.Published["paintedwolf.review_reason"] = "spoofed_pub"
	gcAuth.FromScenario = true
	gcAuth.fixtureReviewValues = map[string]any{
		"paintedwolf.review_reason": "authoritative_reason",
	}
	actAuth, err := activationWithDeclaration(gcAuth, installed)
	if err != nil {
		t.Fatalf("activationWithDeclaration(authoritative): %v", err)
	}
	if got := actAuth["paintedwolf.review_reason"]; got != "authoritative_reason" {
		t.Fatalf("paintedwolf.review_reason = %v, want authoritative_reason", got)
	}
}

func compileReviewContractPipeline(t *testing.T) (*EngineDeclaration, *GuardPipeline) {
	t.Helper()
	installed := InstalledEngineDeclaration()
	if installed == nil {
		t.Fatal("InstalledEngineDeclaration returned nil")
	}
	env, err := installed.Environment()
	if err != nil {
		t.Fatalf("installed.Environment(): %v", err)
	}

	ruleYAML := `
spec_version: "1.0"
id: REVIEW_BINDING_CONTRACT_RULE
namespace: test.review
kind: policy
on: tool.rejected
selector: {}
requires_facts: [paintedwolf.review_reason]
effect: block
on_error: fail_closed
when: 'paintedwolf.review_reason == "authoritative_reason"'
what: "review blocked"
cause: "{{ paintedwolf.review_reason }}"
`
	var rawDoc any
	if err := yaml.Unmarshal([]byte(ruleYAML), &rawDoc); err != nil {
		t.Fatalf("unmarshal rule YAML: %v", err)
	}
	doc, _, err := oarcore.LoadDocument(rawDoc, env)
	if err != nil {
		t.Fatalf("compile OAR rule: %v", err)
	}
	rule := &Rule{
		ID:        doc.ID,
		Code:      policycodetest.Declare(t, doc.ID),
		Namespace: doc.Namespace,
		Kind:      KindPolicy,
		Anchor:    AnchorToolRejected,
		Effect:    oarcore.EffectBlock,
		OnError:   "fail_closed",
		When:      `paintedwolf.review_reason == "authoritative_reason"`,
		document:  doc,
	}
	rs := NewRuleSet([]*Rule{rule})
	pipeline := NewGuardPipeline(rs, nil, NewCounterStore())
	pipeline.EnableAnchor(AnchorToolRejected)
	return installed, pipeline
}

func TestReviewFactRuleEvaluationIsolationAndDiagnostics(t *testing.T) {
	installed, pipeline := compileReviewContractPipeline(t)

	t.Run("conflicting_published_and_observation_data_cannot_trigger_or_override", func(t *testing.T) {
		gc := NewGuardContext()
		gc.ObservationData = map[string]any{"review_reason": "authoritative_reason"}
		gc.Published["paintedwolf.review_reason"] = "authoritative_reason"
		res, err := pipeline.EvaluateBlock(t.Context(), AnchorToolRejected, gc)
		if err != nil {
			t.Fatalf("EvaluateBlock: %v", err)
		}
		if res.Decision != nil {
			t.Fatalf("spoofed Published/ObservationData must not fire rule, got %+v", res.Decision)
		}
	})

	t.Run("absent_detail_at_applicable_anchor_clears_stale_values", func(t *testing.T) {
		gc := NewGuardContext()
		gc.Published["paintedwolf.review_reason"] = "authoritative_reason"
		gc.FromScenario = true
		gc.fixtureReviewValues = map[string]any{
			"paintedwolf.review_attempt": 2,
		}
		res, err := pipeline.EvaluateBlock(t.Context(), AnchorToolRejected, gc)
		if err != nil {
			t.Fatalf("EvaluateBlock: %v", err)
		}
		if res.Decision != nil {
			t.Fatalf("absent review_reason must not inherit stale Published value, got %+v", res.Decision)
		}
	})

	t.Run("malformed_detail_surfaces_through_oar_error_contract", func(t *testing.T) {
		gc := NewGuardContext()
		gc.FromScenario = true
		gc.fixtureReviewValues = map[string]any{
			"paintedwolf.review_attempt": "not-an-int",
		}
		res, err := pipeline.EvaluateBlock(t.Context(), AnchorToolRejected, gc)
		if err != nil {
			t.Fatalf("EvaluateBlock: %v", err)
		}
		if len(res.Trace.Entries) == 0 || res.Trace.Entries[0].Outcome != TraceErrored || res.Trace.Entries[0].Error == "" {
			t.Fatalf("malformed review detail must surface TraceErrored diagnostic, got trace=%+v", res.Trace.Entries)
		}
		if res.Decision == nil || res.Decision.Effect != oarcore.EffectBlock {
			t.Fatalf("fail_closed rule must block on binding error, got decision=%+v", res.Decision)
		}
		if act, actErr := activationWithDeclaration(gc, installed); actErr == nil || act != nil {
			t.Fatalf("malformed review detail must not produce activation map, got act=%v err=%v", act != nil, actErr)
		}
	})

	t.Run("unauthenticated_carriers_surface_through_oar_error_contract", func(t *testing.T) {
		gc := NewGuardContext()
		gc.Anchor = AnchorToolRejected
		gc.ReviewObservation = &reviewdetails.Details{}
		res, err := pipeline.EvaluateBlock(t.Context(), AnchorToolRejected, gc)
		if err != nil {
			t.Fatalf("EvaluateBlock: %v", err)
		}
		if len(res.Trace.Entries) == 0 || res.Trace.Entries[0].Outcome != TraceErrored || res.Trace.Entries[0].Error == "" {
			t.Fatalf("zero_review_details must surface TraceErrored diagnostic, got trace=%+v", res.Trace.Entries)
		}
		if res.Decision == nil || res.Decision.Effect != oarcore.EffectBlock {
			t.Fatalf("fail_closed rule must block on unauthenticated carrier, got decision=%+v", res.Decision)
		}
		if act, actErr := activationWithDeclaration(gc, installed); actErr == nil || act != nil {
			t.Fatalf("unauthenticated carrier must not produce activation map, got act=%v err=%v", act != nil, actErr)
		}
	})

	t.Run("wrong_domain_fact_rejected_at_review_publication_boundary", func(t *testing.T) {
		gc := NewGuardContext()
		gc.Anchor = AnchorToolRejected
		gc.FromScenario = true
		gc.fixtureReviewValues = map[string]any{
			"paintedwolf.session_role": "worker",
		}
		res, err := pipeline.EvaluateBlock(t.Context(), AnchorToolRejected, gc)
		if err != nil {
			t.Fatalf("EvaluateBlock: %v", err)
		}
		if len(res.Trace.Entries) == 0 || res.Trace.Entries[0].Outcome != TraceErrored || res.Trace.Entries[0].Error == "" {
			t.Fatalf("wrong-domain fact in review boundary must fail closed with diagnostic, got trace=%+v", res.Trace.Entries)
		}
		if res.Decision == nil || res.Decision.Effect != oarcore.EffectBlock {
			t.Fatalf("fail_closed rule must block on wrong-domain review fact, got decision=%+v", res.Decision)
		}
		if act, actErr := activationWithDeclaration(gc, installed); actErr == nil || act != nil {
			t.Fatalf("wrong-domain review fact must not produce activation map, got act=%v err=%v", act != nil, actErr)
		}
	})
}

func TestReviewFactFixtureAdapterAndCapturedDeclaration(t *testing.T) {
	installed, pipeline := compileReviewContractPipeline(t)

	t.Run("fixture_adapter_validates_type_and_anchor_context", func(t *testing.T) {
		// Valid fixture at tool.rejected fires the compiled rule.
		gcValid, _ := factsToContext(map[string]any{
			"anchor":        AnchorToolRejected,
			"review_reason": "authoritative_reason",
		})
		res, err := pipeline.EvaluateBlock(t.Context(), AnchorToolRejected, gcValid)
		if err != nil {
			t.Fatalf("EvaluateBlock(valid fixture): %v", err)
		}
		if res.Decision == nil || res.Decision.Code.String() != "REVIEW_BINDING_CONTRACT_RULE" {
			t.Fatalf("valid review fixture must fire rule, got %+v", res.Decision)
		}

		// Bad type in fixture is rejected by typed binding validation.
		gcBadType, _ := factsToContext(map[string]any{
			"anchor":         AnchorToolRejected,
			"review_attempt": "not-an-int",
		})
		if act, err := activationWithDeclaration(gcBadType, installed); err == nil || act != nil {
			t.Fatalf("bad-type review fixture must fail validation with nil activation, got act=%v err=%v", act != nil, err)
		}

		// Inapplicable anchor in fixture is rejected by typed binding validation.
		gcBadAnchor, _ := factsToContext(map[string]any{
			"anchor":        AnchorToolPreInvoke,
			"review_reason": "authoritative_reason",
		})
		if act, err := activationWithDeclaration(gcBadAnchor, installed); err == nil || act != nil {
			t.Fatalf("inapplicable-anchor review fixture must fail validation with nil activation, got act=%v err=%v", act != nil, err)
		}
	})

	t.Run("captured_declaration_is_used_even_when_installed_declaration_reloads", func(t *testing.T) {
		reloaded := *installed
		reloaded.HostFacts = make([]HostFactDecl, 0, len(installed.HostFacts))
		for _, f := range installed.HostFacts {
			if f.Name == "paintedwolf.review_reason" {
				continue
			}
			reloaded.HostFacts = append(reloaded.HostFacts, f)
		}

		prev := InstalledEngineDeclaration()
		if err := InstallEngineDeclaration(&reloaded); err != nil {
			t.Fatalf("InstallEngineDeclaration(reloaded): %v", err)
		}
		t.Cleanup(func() {
			if prev != nil {
				_ = InstallEngineDeclaration(prev)
			}
		})

		gc := NewGuardContext()
		gc.Anchor = AnchorToolRejected
		gc.CaptureDeclaration(installed)
		gc.FromScenario = true
		gc.fixtureReviewValues = map[string]any{
			"paintedwolf.review_reason": "authoritative_reason",
		}
		act, err := activationWithDeclaration(gc, gc.effectiveDeclaration())
		if err != nil {
			t.Fatalf("activationWithDeclaration with captured decl failed: %v", err)
		}
		if act["paintedwolf.review_reason"] != "authoritative_reason" {
			t.Fatalf("captured declaration did not publish review_reason: got %v", act["paintedwolf.review_reason"])
		}
		if _, err := activationWithDeclaration(gc, &reloaded); err == nil {
			t.Fatal("reloaded declaration without review_reason binding should reject ReviewObservation")
		}
	})
}

func TestHostBindingSetCachesOnceAcrossConcurrentReadsAndReload(t *testing.T) {
	installed := InstalledEngineDeclaration()
	if installed == nil {
		t.Fatal("InstalledEngineDeclaration returned nil")
	}
	baseSet, err := installed.HostBindingSet()
	if err != nil {
		t.Fatalf("HostBindingSet(installed): %v", err)
	}

	// Verify hostBindingsInit runs a local counted builder EXACTLY ONCE under concurrent cold reads.
	raw, err := config.Read(config.OARProfile)
	if err != nil {
		t.Fatalf("config.Read(OARProfile): %v", err)
	}
	coldDecl, err := ParseEngineDeclarationShape(raw)
	if err != nil {
		t.Fatalf("ParseEngineDeclarationShape: %v", err)
	}

	var localBuilds atomic.Int64
	localInit := &hostBindingsInit{decl: coldDecl}
	const readers = 8
	localSets := make([]*BindingSet, readers)
	coldSets := make([]*BindingSet, readers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range readers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			res := localInit.get(func() *resolvedHostBindings {
				localBuilds.Add(1)
				return resolveHostBindingsOnce(coldDecl)
			})
			if res.err != nil {
				t.Errorf("localInit.get: %v", res.err)
				return
			}
			localSets[idx] = res.set

			s, err := coldDecl.HostBindingSet()
			if err != nil {
				t.Errorf("concurrent HostBindingSet(cold): %v", err)
				return
			}
			coldSets[idx] = s
			_ = reservedReviewFactNames(coldDecl)
		}(i)
	}
	close(start)
	wg.Wait()

	if got := localBuilds.Load(); got != 1 {
		t.Fatalf("hostBindingsInit executed builder %d times under concurrency, want exactly 1", got)
	}
	if coldSets[0] == nil || coldSets[0] == baseSet {
		t.Fatal("parsed cold declaration must resolve its own distinct BindingSet")
	}
	for i := 1; i < readers; i++ {
		if localSets[i] != localSets[0] || coldSets[i] != coldSets[0] {
			t.Fatalf("concurrent reader %d got distinct BindingSet pointer", i)
		}
	}

	// Shallow-copying installed and mutating HostFacts WITHOUT resetting any private field
	// must never inherit installed's stale snapshot or mutate installed.
	shallow := *installed
	shallow.HostFacts = make([]HostFactDecl, 0, len(installed.HostFacts))
	for _, f := range installed.HostFacts {
		if f.Name == "paintedwolf.review_reason" {
			continue
		}
		shallow.HostFacts = append(shallow.HostFacts, f)
	}
	if reservedReviewFactNames(&shallow)["paintedwolf.review_reason"] {
		t.Fatal("shallow-copied declaration without review_reason review_detail inherited stale reserved set")
	}
	if !reservedReviewFactNames(installed)["paintedwolf.review_reason"] {
		t.Fatal("installed declaration must retain paintedwolf.review_reason in its precomputed reserved set")
	}
	shallowSet, err := shallow.ResolveHostBindings()
	if err != nil {
		t.Fatalf("shallow.ResolveHostBindings(): %v", err)
	}
	if shallowSet == baseSet {
		t.Fatal("shallow.ResolveHostBindings() must not alias installed BindingSet")
	}

	// Invalid custom declarations (both env-invalid and env-valid-but-binding-invalid)
	// must fail InstallEngineDeclaration and installDeclarationRaw BEFORE replacing the installed declaration.
	invalid := &EngineDeclaration{Host: "invalid host!"}
	if err := InstallEngineDeclaration(invalid); err == nil {
		t.Fatal("InstallEngineDeclaration must reject env-invalid custom declaration")
	}
	if InstalledEngineDeclaration() != installed {
		t.Fatal("failed InstallEngineDeclaration must not replace installed declaration")
	}
	if _, err := invalid.HostBindingSet(); err == nil {
		t.Fatal("invalid declaration must fail HostBindingSet")
	}

	// Environment-valid but binding-invalid declaration: omits tool.rejected anchor while
	// declaring review_detail facts (which require AnchorToolRejected), so Environment()
	// succeeds while requireHostBindings() fails.
	bindingInvalid := *installed
	bindingInvalid.HostAnchors = make([]string, 0, len(installed.HostAnchors))
	for _, a := range installed.HostAnchors {
		if a != AnchorToolRejected {
			bindingInvalid.HostAnchors = append(bindingInvalid.HostAnchors, a)
		}
	}
	if _, err := bindingInvalid.Environment(); err != nil {
		t.Fatalf("bindingInvalid fixture should have a valid Environment(), got %v", err)
	}
	if err := InstallEngineDeclaration(&bindingInvalid); err == nil {
		t.Fatalf("InstallEngineDeclaration must reject env-valid/binding-invalid declaration missing %s", AnchorToolRejected)
	}
	if InstalledEngineDeclaration() != installed {
		t.Fatal("binding-invalid InstallEngineDeclaration must not replace installed declaration")
	}
	bindingInvalidYAML, err := yaml.Marshal(&bindingInvalid)
	if err != nil {
		t.Fatalf("marshal bindingInvalid: %v", err)
	}
	if err := installDeclarationRaw("", bindingInvalidYAML); err == nil {
		t.Fatalf("installDeclarationRaw must reject env-valid/binding-invalid declaration missing %s", AnchorToolRejected)
	}
	if InstalledEngineDeclaration() != installed {
		t.Fatal("binding-invalid installDeclarationRaw must not replace installed declaration")
	}
}

func TestHostBindingsRejectMismatchedDeclaredTypesForMigratedProducers(t *testing.T) {
	installed := InstalledEngineDeclaration()
	t.Cleanup(func() {
		if err := InstallEngineDeclaration(installed); err != nil {
			t.Fatalf("restore installed declaration: %v", err)
		}
	})

	cases := []struct {
		name     string
		factName string
		badType  oarcore.FactType
	}{
		{name: "review string declared as int", factName: "paintedwolf.review_reason", badType: oarcore.TypeInt},
		{name: "review int declared as string", factName: "paintedwolf.review_attempt", badType: oarcore.TypeString},
		{name: "engine anchor declared as int", factName: "paintedwolf.anchor", badType: oarcore.TypeInt},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mutated := *installed
			mutated.HostFacts = append([]HostFactDecl(nil), installed.HostFacts...)
			found := false
			for i := range mutated.HostFacts {
				if mutated.HostFacts[i].Name == tc.factName {
					mutated.HostFacts[i].Type = string(tc.badType)
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("fact %s not found in installed HostFacts", tc.factName)
			}
			if set, err := HostBindings(&mutated); err == nil || set != nil {
				t.Fatalf("HostBindings must reject mismatched type for %s, got set=%v err=%v", tc.factName, set != nil, err)
			}
			if err := InstallEngineDeclaration(&mutated); err == nil {
				t.Fatalf("InstallEngineDeclaration must reject mismatched type for %s", tc.factName)
			}
			if InstalledEngineDeclaration() != installed {
				t.Fatal("failed InstallEngineDeclaration replaced active declaration")
			}
		})
	}
}

func TestReviewPublicationExercisesDeclaredTypedKey(t *testing.T) {
	decl := InstalledEngineDeclaration()
	set, err := decl.HostBindingSet()
	if err != nil {
		t.Fatalf("HostBindingSet(): %v", err)
	}
	if got := shippedReviewDetailBindings["paintedwolf.review_reason"].registration.FactType; got != oarcore.TypeString {
		t.Fatalf("review_reason registration type = %s, want string", got)
	}
	if got := shippedReviewDetailBindings["paintedwolf.review_attempt"].registration.FactType; got != oarcore.TypeInt {
		t.Fatalf("review_attempt registration type = %s, want int", got)
	}

	// PublishFact must reject a FactKey whose Type disagrees with the bound declaration.
	pub, err := set.NewPublisher(EvaluationContext{Anchor: AnchorToolRejected})
	if err != nil {
		t.Fatalf("NewPublisher: %v", err)
	}
	if strings.TrimSpace(ReviewDetailSourceSymbol) == "" {
		t.Fatal("ReviewDetailSourceSymbol must be non-empty")
	}
	srcPub, err := pub.forSource(ReviewDetailSourceSymbol)
	if err != nil {
		t.Fatalf("ForSource: %v", err)
	}
	badKey := FactKey[string]{Name: "paintedwolf.review_reason", Type: oarcore.TypeInt}
	if err := PublishFact(srcPub, badKey, "uncited"); err == nil {
		t.Fatal("PublishFact must reject mismatched key.Type, got nil")
	}
	if pub.Present(badKey.Name) {
		t.Fatalf("mismatched key.Type write must not publish %s", badKey.Name)
	}

	// Real review publication exercises the typed review bindings and rejects wrong value types.
	gc := &GuardContext{
		Anchor:       AnchorToolRejected,
		FromScenario: true,
		fixtureReviewValues: map[string]any{
			"paintedwolf.review_reason":  "uncited_reviewers",
			"paintedwolf.review_attempt": 2,
		},
	}
	out, err := activationWithDeclaration(gc, decl)
	if err != nil {
		t.Fatalf("activationWithDeclaration: %v", err)
	}
	if got := out["paintedwolf.review_reason"]; got != "uncited_reviewers" {
		t.Fatalf("review_reason = %#v, want uncited_reviewers", got)
	}
	if got := out["paintedwolf.review_attempt"]; got != int64(2) {
		t.Fatalf("review_attempt = %#v, want int64(2)", got)
	}

	gc.fixtureReviewValues["paintedwolf.review_reason"] = 42
	if badOut, err := activationWithDeclaration(gc, decl); err == nil || badOut != nil {
		t.Fatalf("activationWithDeclaration must reject wrong-typed value for typed review key, got out=%v err=%v", badOut != nil, err)
	}
}
