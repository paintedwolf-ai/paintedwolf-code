package oar

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/oarcore"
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
				return zeroValueForOARType(sig.Ret), nil
			},
		})
	}
	return regs
}

func TestBindingAssemblyRejectsMissingDuplicateWrongContextAndExtra(t *testing.T) {
	t.Parallel()
	decl := customConformanceDeclaration(t)
	env, err := decl.Environment()
	if err != nil {
		t.Fatalf("resolve custom env: %v", err)
	}

	t.Run("closed_contract_accepts_complete_custom_environment", func(t *testing.T) {
		resolved, err := decl.ResolveBindingEnvironment(completeCustomBindings(env), AssemblyOptions{RequireComplete: true})
		if err != nil {
			t.Fatalf("complete custom binding assembly failed: %v", err)
		}
		got, err := resolved.Bindings.CallFunction("acme.lookup", EvaluationContext{Anchor: "acme.pre"}, "hello")
		if err != nil || got != int64(5) {
			t.Fatalf("CallFunction(acme.lookup) = (%v, %v), want (5, nil)", got, err)
		}
	})

	t.Run("rejects_missing_fact_in_closed_mode", func(t *testing.T) {
		regs := completeCustomBindings(env)
		filtered := make([]BindingRegistration, 0, len(regs)-1)
		for _, r := range regs {
			if r.Name != "acme.flag" {
				filtered = append(filtered, r)
			}
		}
		_, err := AssembleBindings(env, filtered, AssemblyOptions{RequireComplete: true})
		if err == nil || !strings.Contains(err.Error(), "missing binding") || !strings.Contains(err.Error(), "acme.flag") {
			t.Fatalf("expected missing binding error for acme.flag, got %v", err)
		}
	})

	t.Run("rejects_missing_function_in_closed_mode", func(t *testing.T) {
		regs := completeCustomBindings(env)
		filtered := make([]BindingRegistration, 0, len(regs)-1)
		for _, r := range regs {
			if r.Name != "acme.lookup" {
				filtered = append(filtered, r)
			}
		}
		_, err := AssembleBindings(env, filtered, AssemblyOptions{RequireComplete: true})
		if err == nil || !strings.Contains(err.Error(), "missing binding") || !strings.Contains(err.Error(), "acme.lookup") {
			t.Fatalf("expected missing binding error for acme.lookup, got %v", err)
		}
	})

	t.Run("rejects_uncovered_applicable_anchor", func(t *testing.T) {
		regs := completeCustomBindings(env)
		for i := range regs {
			if regs[i].Name == "acme.note" {
				regs[i].Applicability = FactApplicability{Anchors: []string{"acme.pre"}}
			}
		}
		_, err := AssembleBindings(env, regs, AssemblyOptions{RequireComplete: true})
		if err == nil || !strings.Contains(err.Error(), "uncovered applicable anchor") || !strings.Contains(err.Error(), "acme.note") {
			t.Fatalf("expected uncovered anchor error for acme.note, got %v", err)
		}
	})

	t.Run("rejects_uncovered_session_role", func(t *testing.T) {
		regs := completeCustomBindings(env)
		for i := range regs {
			if regs[i].Name == "acme.note" {
				regs[i].Applicability = FactApplicability{
					AllApplicableAnchors: true,
					SessionRoles:         []string{SessionRoleCoordinator},
				}
			}
		}
		_, err := AssembleBindings(env, regs, AssemblyOptions{RequireComplete: true})
		if err == nil || !strings.Contains(err.Error(), "uncovered applicable anchor") {
			t.Fatalf("expected uncovered role/anchor error, got %v", err)
		}
	})

	t.Run("rejects_duplicate_and_overlapping_bindings", func(t *testing.T) {
		key := NewFactKey[string]("acme.note", oarcore.TypeString)
		regA := ScalarBinding(key, FactSource{Symbol: "acme.a", Kind: SourceTypedEvent},
			FactApplicability{Anchors: []string{"acme.pre", "acme.post"}}, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative)
		regB := ScalarBinding(key, FactSource{Symbol: "acme.b", Kind: SourceTypedEvent},
			FactApplicability{Anchors: []string{"acme.post"}}, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative)
		_, err := AssembleBindings(env, []BindingRegistration{regA, regB}, AssemblyOptions{RequireComplete: false})
		if err == nil || !strings.Contains(err.Error(), "overlapping applicability") {
			t.Fatalf("expected overlapping applicability error, got %v", err)
		}
	})

	t.Run("accepts_disjoint_event_kinds_for_same_fact_and_anchor", func(t *testing.T) {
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
		srcA, err := pubA.ForSource("acme.eventA")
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
		srcWrong, err := pubWrong.ForSource("acme.eventA")
		if err != nil {
			t.Fatalf("ForSource(acme.eventA): %v", err)
		}
		if err := PublishFact(srcWrong, key, "wrong"); err == nil || !strings.Contains(err.Error(), "not applicable") {
			t.Fatalf("expected wrong-context error for ev_other, got %v", err)
		}
	})

	t.Run("rejects_extra_undeclared_fact_and_anchor", func(t *testing.T) {
		extraKey := NewFactKey[string]("acme.undeclared", oarcore.TypeString)
		_, err := AssembleBindings(env, []BindingRegistration{
			ScalarBinding(extraKey, FactSource{Symbol: "acme.extra", Kind: SourceTypedEvent},
				FactApplicability{AllApplicableAnchors: true}, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		}, AssemblyOptions{RequireComplete: false})
		if err == nil || !strings.Contains(err.Error(), "undeclared fact") {
			t.Fatalf("expected undeclared fact error, got %v", err)
		}

		validKey := NewFactKey[string]("acme.note", oarcore.TypeString)
		_, err = AssembleBindings(env, []BindingRegistration{
			ScalarBinding(validKey, FactSource{Symbol: "acme.bad_anchor", Kind: SourceTypedEvent},
				FactApplicability{Anchors: []string{"acme.not_declared"}}, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		}, AssemblyOptions{RequireComplete: false})
		if err == nil || !strings.Contains(err.Error(), "undeclared anchor") {
			t.Fatalf("expected undeclared anchor error, got %v", err)
		}
	})

	t.Run("rejects_type_and_signature_mismatches", func(t *testing.T) {
		wrongTypeKey := NewFactKey[int]("acme.note", oarcore.TypeInt)
		_, err := AssembleBindings(env, []BindingRegistration{
			ScalarBinding(wrongTypeKey, FactSource{Symbol: "acme.bad_type", Kind: SourceTypedEvent},
				FactApplicability{AllApplicableAnchors: true}, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		}, AssemblyOptions{RequireComplete: false})
		if err == nil || !strings.Contains(err.Error(), "type mismatch") {
			t.Fatalf("expected type mismatch error, got %v", err)
		}

		wrongFnKey := NewFunctionKey[string, bool]("acme.lookup", oarcore.FunctionSig{Arg: oarcore.TypeString, Ret: oarcore.TypeBool})
		_, err = AssembleBindings(env, []BindingRegistration{
			CallableBinding(wrongFnKey, FactSource{Symbol: "acme.bad_sig", Kind: SourcePureDerivation},
				FactApplicability{AllApplicableAnchors: true}, AbsenceZeroDefault, AuthorityAuthoritative,
				func(EvaluationContext, string) (bool, error) { return true, nil }),
		}, AssemblyOptions{RequireComplete: false})
		if err == nil || !strings.Contains(err.Error(), "signature mismatch") {
			t.Fatalf("expected signature mismatch error, got %v", err)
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
	if _, err := pubPre.ForSource("acme.unregistered_source"); err == nil || !strings.Contains(err.Error(), "unregistered source") {
		t.Fatalf("expected unregistered source rejection, got %v", err)
	}
	flagSrc, err := pubPre.ForSource("acme.flag_src")
	if err != nil {
		t.Fatalf("ForSource(acme.flag_src): %v", err)
	}
	noteSrcPre, err := pubPre.ForSource("acme.note_src")
	if err != nil {
		t.Fatalf("ForSource(acme.note_src): %v", err)
	}
	// Source impersonation: acme.note_src cannot publish acme.flag (bound to acme.flag_src).
	if err := PublishFact(noteSrcPre, flagKey, true); err == nil || !strings.Contains(err.Error(), "cannot publish fact bound to") {
		t.Fatalf("expected source impersonation rejection, got %v", err)
	}
	// Wrong-context write at acme.pre for acme.note (bound only to acme.rejected) fails.
	if err := PublishFact(noteSrcPre, noteKey, "wrong-anchor"); err == nil || !strings.Contains(err.Error(), "not applicable") {
		t.Fatalf("expected wrong-context rejection, got %v", err)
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

	// Authority precedence: diagnostic cannot write engine facts and cannot override authoritative.
	pubRej, err := set.NewPublisher(EvaluationContext{Anchor: "acme.rejected"})
	if err != nil {
		t.Fatalf("NewPublisher(acme.rejected): %v", err)
	}
	if err := pubRej.ValidateRequired(); err == nil || !strings.Contains(err.Error(), "required fact absent") {
		t.Fatalf("expected required fact error before write, got %v", err)
	}
	diagPub, err := pubRej.Diagnostic("diag.metadata")
	if err != nil {
		t.Fatalf("Diagnostic: %v", err)
	}
	if err := PublishDiagnosticFact(diagPub, counterKey, int64(99)); err == nil || !strings.Contains(err.Error(), "engine-authority") {
		t.Fatalf("expected diagnostic write to engine fact to be rejected, got %v", err)
	}
	if err := PublishDiagnosticFact(diagPub, noteKey, "diag-low"); err != nil {
		t.Fatalf("diagnostic write failed: %v", err)
	}
	noteSrcRej, err := pubRej.ForSource("acme.note_src")
	if err != nil {
		t.Fatalf("ForSource(acme.note_src): %v", err)
	}
	if err := PublishFact(noteSrcRej, noteKey, "auth-real"); err != nil {
		t.Fatalf("authoritative override failed: %v", err)
	}
	if err := PublishDiagnosticFact(diagPub, noteKey, "diag-spoof"); err != nil {
		t.Fatalf("lower-authority diagnostic write should be ignored without error, got %v", err)
	}
	got, ok := noteKey.Read(pubRej.Project())
	if !ok || got != "auth-real" {
		t.Fatalf("authoritative value was overwritten: got %q, want %q", got, "auth-real")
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
			pruned := make([]BindingRegistration, 0, len(fullRegs)-1)
			for _, r := range fullRegs {
				if r.Name != tc.name {
					pruned = append(pruned, r)
				}
			}
			if len(pruned) != len(fullRegs)-1 {
				t.Fatalf("expected to prune exactly one registration for %s", tc.name)
			}
			_, err := assembleHostBindings(installed, env, pruned)
			if err == nil || !strings.Contains(err.Error(), "missing binding") || !strings.Contains(err.Error(), tc.name) {
				t.Fatalf("omitting %s (%s) must fail assembly with missing binding naming %s, got %v", tc.domain, tc.name, tc.name, err)
			}
		})
	}

	// Verify wrong-context isolation on activation(gc): review_reason is bound to tool.rejected, not tool.pre_invoke.
	gcPre := NewGuardContext()
	gcPre.Anchor = AnchorToolPreInvoke
	gcPre.ObservationData = map[string]any{"review_reason": "spoofed_at_pre_invoke"}
	actPre := activation(gcPre)
	if v, exists := actPre["paintedwolf.review_reason"]; exists && v != "" {
		t.Fatalf("review_reason leaked into inapplicable anchor %s: %v", AnchorToolPreInvoke, v)
	}

	gcRej := NewGuardContext()
	gcRej.Anchor = AnchorToolRejected
	gcRej.ObservationData = map[string]any{"review_reason": "real_refusal_reason"}
	actRej := activation(gcRej)
	if got := actRej["paintedwolf.review_reason"]; got != "real_refusal_reason" {
		t.Fatalf("review_reason at %s = %v, want real_refusal_reason", AnchorToolRejected, got)
	}
}
