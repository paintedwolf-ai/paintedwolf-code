package oar

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/oarcore"
)

const reviewDetailSourceSymbol = "github.com/lycaon/lycaon/internal/workflow/review.rejectSubmitVerdict"

// HostBindings assembles and validates the host's typed OAR bindings against decl.
// While full producer migration across every domain is in progress, assembly runs in
// interim mode (RequireComplete: false) while strictly enforcing completeness for
// all engine-maintained facts, occurrence identity facts, review detail facts, and
// all declared observation functions.
func HostBindings(decl *EngineDeclaration) (*BindingSet, error) {
	if decl == nil {
		return nil, fmt.Errorf("oar host bindings: nil engine declaration")
	}
	env, err := decl.Environment()
	if err != nil {
		return nil, err
	}
	regs, requiredFacts, requiredFns, err := buildHostBindingRegistrations(decl, env)
	if err != nil {
		return nil, err
	}
	return AssembleBindings(env, regs, AssemblyOptions{
		RequireComplete:   false,
		RequiredFacts:     requiredFacts,
		RequiredFunctions: requiredFns,
	})
}

func buildHostBindingRegistrations(
	decl *EngineDeclaration,
	env *oarcore.Environment,
) (regs []BindingRegistration, requiredFacts, requiredFns []string, err error) {
	regs = append(regs, engineIdentityRegistrations(env)...)
	for _, r := range regs {
		requiredFacts = append(requiredFacts, r.Name)
	}
	reviewRegs, err := reviewDetailRegistrations(decl, env)
	if err != nil {
		return nil, nil, nil, err
	}
	regs = append(regs, reviewRegs...)

	fnRegs := hostFunctionRegistrations(env)
	for _, r := range fnRegs {
		requiredFns = append(requiredFns, r.Name)
	}
	regs = append(regs, fnRegs...)
	return regs, requiredFacts, requiredFns, nil
}

func engineIdentityRegistrations(env *oarcore.Environment) []BindingRegistration {
	engineFacts := []struct {
		name   string
		kind   FactSourceKind
		symbol string
		cap    CapturePoint
	}{
		{"fire_count", SourceEngineCounter, "github.com/lycaon/lycaon/internal/oar.CounterStore", CaptureEngineCounter},
		{"breaker_count", SourceEngineCounter, "github.com/lycaon/lycaon/internal/oar.CounterStore", CaptureEngineCounter},
		{"same_code_reject_run", SourceEngineCounter, "github.com/lycaon/lycaon/internal/oar.CounterStore", CaptureEngineCounter},
		{"same_call_run", SourceEngineCounter, "github.com/lycaon/lycaon/internal/oar.CounterStore", CaptureEngineCounter},
		{"paintedwolf.anchor", SourceTypedEvent, "github.com/lycaon/lycaon/internal/oar.publishOccurrenceAnchor", CaptureOccurrence},
		{"paintedwolf.rejection_code", SourceTypedEvent, "github.com/lycaon/lycaon/internal/toolfeedback.ApplyToolRejectObservations", CaptureOccurrence},
		{"paintedwolf.session_role", SourceTypedEvent, "github.com/lycaon/lycaon/internal/oar.GuardContext", CaptureOccurrence},
		{"paintedwolf.tool_profile", SourceTypedEvent, "github.com/lycaon/lycaon/internal/oar.GuardContext", CaptureOccurrence},
		{"paintedwolf.session_posture", SourceTypedEvent, "github.com/lycaon/lycaon/internal/oar.GuardContext", CaptureOccurrence},
		{"paintedwolf.principal", SourceTypedEvent, "github.com/lycaon/lycaon/internal/oar.GuardContext", CaptureOccurrence},
		{"paintedwolf.principal_roles", SourceTypedEvent, "github.com/lycaon/lycaon/internal/oar.GuardContext", CaptureOccurrence},
		{"paintedwolf.credential_decisions", SourceEngineCounter, "github.com/lycaon/lycaon/internal/oar.CounterStore", CaptureEngineCounter},
	}
	out := make([]BindingRegistration, 0, len(engineFacts))
	for _, item := range engineFacts {
		decl, ok := env.Facts[item.name]
		if !ok {
			continue
		}
		out = append(out, BindingRegistration{
			Kind:          BindingKindFact,
			Name:          item.name,
			FactType:      decl.Type,
			Source:        FactSource{Symbol: item.symbol, Kind: item.kind},
			Applicability: FactApplicability{AllApplicableAnchors: true},
			Capture:       item.cap,
			Absence:       AbsenceZeroDefault,
			Authority:     AuthorityEngine,
		})
	}
	return out
}

func reviewDetailRegistrations(decl *EngineDeclaration, env *oarcore.Environment) ([]BindingRegistration, error) {
	if decl == nil {
		return nil, nil
	}
	var out []BindingRegistration
	for _, f := range decl.HostFacts {
		if strings.TrimSpace(f.ReviewDetail) == "" {
			continue
		}
		factDecl, ok := env.Facts[f.Name]
		if !ok {
			return nil, fmt.Errorf("oar host bindings: review detail fact %s missing from environment", f.Name)
		}
		out = append(out, BindingRegistration{
			Kind:     BindingKindFact,
			Name:     f.Name,
			FactType: factDecl.Type,
			Source: FactSource{
				Symbol:      reviewDetailSourceSymbol,
				Kind:        SourceReviewDetail,
				Description: fmt.Sprintf("review refusal detail %q", f.ReviewDetail),
			},
			Applicability: FactApplicability{Anchors: []string{AnchorToolRejected}},
			Capture:       CaptureOccurrence,
			Absence:       AbsenceZeroDefault,
			Authority:     AuthorityAuthoritative,
		})
	}
	return out, nil
}

func hostFunctionRegistrations(env *oarcore.Environment) []BindingRegistration {
	out := make([]BindingRegistration, 0, len(env.Functions))
	for name, fnDecl := range env.Functions {
		fnName := name
		sig := fnDecl.Sig
		out = append(out, BindingRegistration{
			Kind:        BindingKindFunction,
			Name:        fnName,
			FunctionSig: sig,
			Source: FactSource{
				Symbol: "github.com/lycaon/lycaon/internal/oar.specObservationFuncs",
				Kind:   SourcePureDerivation,
			},
			Applicability: FactApplicability{AllApplicableAnchors: true},
			Capture:       CaptureFunction,
			Absence:       AbsenceZeroDefault,
			Authority:     AuthorityAuthoritative,
			Function: func(arg any) (any, error) {
				return zeroValueForOARType(sig.Ret), nil
			},
		})
	}
	return out
}

func (d *EngineDeclaration) requireHostBindings() error {
	bindings, err := HostBindings(d)
	if err != nil {
		return err
	}
	d.bindings = bindings
	return nil
}

// HostBindingSet returns the validated BindingSet for d, assembling it lazily if needed.
func (d *EngineDeclaration) HostBindingSet() (*BindingSet, error) {
	if d == nil {
		return nil, fmt.Errorf("oar host bindings: nil engine declaration")
	}
	if d.bindings != nil {
		return d.bindings, nil
	}
	return HostBindings(d)
}

// publishTypedReviewFacts routes declared review_detail facts through the validated
// typed BindingSet publisher when evaluating at an applicable anchor, ensuring
// authoritative review refusal details are typed and cannot be overwritten by
// lower-authority diagnostic metadata or published at inapplicable anchors.
func publishTypedReviewFacts(gc *GuardContext, out map[string]any) {
	if gc == nil || gc.Anchor == "" {
		return
	}
	decl := InstalledEngineDeclaration()
	if decl == nil {
		return
	}
	bindings, err := decl.HostBindingSet()
	if err != nil {
		return
	}
	pub, err := bindings.NewPublisher(EvaluationContext{
		Anchor:      gc.Anchor,
		SessionRole: gc.Session.Role,
	})
	if err != nil {
		return
	}
	for _, f := range decl.HostFacts {
		if strings.TrimSpace(f.ReviewDetail) == "" {
			continue
		}
		bare, ok := strings.CutPrefix(f.Name, decl.Host+".")
		if !ok {
			continue
		}
		if raw, exists := gc.ObservationData[bare]; exists {
			if err := pub.PublishValue(f.Name, raw); err == nil {
				out[f.Name] = pub.Project()[f.Name]
				continue
			}
		}
		// If the binding is not applicable at this anchor (for example, tool.pre_invoke),
		// do not let untrusted diagnostic data publish a review fact here.
		if _, selErr := bindings.selectFactBinding(f.Name, pub.evalCtx); selErr != nil {
			delete(out, f.Name)
		}
	}
}
