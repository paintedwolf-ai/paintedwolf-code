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
			Function: func(arg any) (any, error) {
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
		if err := PublishFact(pubA, key, "from-a"); err != nil {
			t.Fatalf("PublishFact(ev_a): %v", err)
		}
		pubWrong, err := set.NewPublisher(EvaluationContext{Anchor: "acme.rejected", EventKind: "ev_other"})
		if err != nil {
			t.Fatalf("NewPublisher(ev_other): %v", err)
		}
		if err := PublishFact(pubWrong, key, "wrong"); err == nil || !strings.Contains(err.Error(), "not applicable") {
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
				func(string) (bool, error) { return true, nil }),
		}, AssemblyOptions{RequireComplete: false})
		if err == nil || !strings.Contains(err.Error(), "signature mismatch") {
			t.Fatalf("expected signature mismatch error, got %v", err)
		}
	})
}

func TestFactPublisherAuthorityPresenceAndWrongContext(t *testing.T) {
	t.Parallel()
	decl := customConformanceDeclaration(t)
	env, err := decl.Environment()
	if err != nil {
		t.Fatalf("env: %v", err)
	}
	flagKey := NewFactKey[bool]("acme.flag", oarcore.TypeBool)
	noteKey := NewFactKey[string]("acme.note", oarcore.TypeString)
	set, err := AssembleBindings(env, []BindingRegistration{
		ScalarBinding(flagKey, FactSource{Symbol: "acme.flag_src", Kind: SourceTypedEvent},
			FactApplicability{Anchors: []string{"acme.pre"}}, CaptureOccurrence, AbsenceExplicitZeroDistinct, AuthorityAuthoritative),
		ScalarBinding(noteKey, FactSource{Symbol: "acme.note_src", Kind: SourceTypedEvent},
			FactApplicability{Anchors: []string{"acme.rejected"}}, CaptureOccurrence, AbsenceRequired, AuthorityAuthoritative),
	}, AssemblyOptions{RequireComplete: false})
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}

	// Wrong-context write at acme.pre for acme.note (bound only to acme.rejected) fails.
	pubPre, err := set.NewPublisher(EvaluationContext{Anchor: "acme.pre"})
	if err != nil {
		t.Fatalf("NewPublisher(acme.pre): %v", err)
	}
	if err := PublishFact(pubPre, noteKey, "wrong-anchor"); err == nil || !strings.Contains(err.Error(), "not applicable") {
		t.Fatalf("expected wrong-context rejection, got %v", err)
	}

	// Absence vs explicit zero distinction.
	if pubPre.Present(flagKey.Name) {
		t.Fatal("acme.flag should not be present before write")
	}
	if err := PublishFact(pubPre, flagKey, false); err != nil {
		t.Fatalf("PublishFact(false): %v", err)
	}
	if !pubPre.Present(flagKey.Name) {
		t.Fatal("acme.flag should be marked present after explicit false write")
	}

	// Authority precedence: diagnostic cannot override authoritative; conflicting same-authority fails.
	pubRej, err := set.NewPublisher(EvaluationContext{Anchor: "acme.rejected"})
	if err != nil {
		t.Fatalf("NewPublisher(acme.rejected): %v", err)
	}
	if err := pubRej.ValidateRequired(); err == nil || !strings.Contains(err.Error(), "required fact absent") {
		t.Fatalf("expected required fact error before write, got %v", err)
	}
	if err := pubRej.PublishWithAuthority(noteKey.Name, "diag-low", AuthorityDiagnostic, "diag.src"); err != nil {
		t.Fatalf("diagnostic write failed: %v", err)
	}
	if err := pubRej.PublishWithAuthority(noteKey.Name, "auth-real", AuthorityAuthoritative, "acme.note_src"); err != nil {
		t.Fatalf("authoritative override failed: %v", err)
	}
	if err := pubRej.PublishWithAuthority(noteKey.Name, "diag-spoof", AuthorityDiagnostic, "diag.spoof"); err != nil {
		t.Fatalf("lower-authority write should be ignored without error, got %v", err)
	}
	got, ok := noteKey.Read(pubRej.Project())
	if !ok || got != "auth-real" {
		t.Fatalf("authoritative value was overwritten: got %q, want %q", got, "auth-real")
	}
	if err := pubRej.PublishWithAuthority(noteKey.Name, "conflict", AuthorityAuthoritative, "other.src"); err == nil || !strings.Contains(err.Error(), "conflicting") {
		t.Fatalf("expected conflicting same-authority error, got %v", err)
	}
}

func TestInstalledHostBindingsValidateAndStayDistinctFromCustom(t *testing.T) {
	t.Parallel()
	installed := InstalledEngineDeclaration()
	if installed == nil {
		t.Fatal("InstalledEngineDeclaration returned nil")
	}
	bindings, err := HostBindings(installed)
	if err != nil {
		t.Fatalf("HostBindings(installed): %v", err)
	}
	if len(bindings.FactBindings("paintedwolf.review_reason")) != 1 {
		t.Fatalf("expected paintedwolf.review_reason binding, got %+v", bindings.FactBindings("paintedwolf.review_reason"))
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
