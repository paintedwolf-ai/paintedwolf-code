package oar

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
)

// resolvedHostBindings caches the validated BindingSet and precomputed reserved review-fact
// names once per effective EngineDeclaration. Stored as an immutable pointer (never a
// value-embedded mutex/Once) so cloning an EngineDeclaration cannot copy locks.
type resolvedHostBindings struct {
	set            *BindingSet
	reservedReview map[string]bool
	err            error
}

var hostBindingsByDecl sync.Map // map[*EngineDeclaration]*resolvedHostBindings

// ReviewDetailSourceSymbol is the compiled producer symbol bound to declared review refusal facts.
const ReviewDetailSourceSymbol = "github.com/lycaon/lycaon/internal/workflow/review.rejectSubmitVerdict"

// HostBindings assembles and validates the host's typed OAR bindings against decl.
// Required facts and functions are derived independently from decl and its resolved
// environment (never from the registration slice itself), covering every declared fact
// (except external tool-property facts registered through their own domain provider),
// review_detail-annotated host facts at AnchorToolRejected, and every observation
// function declared in the resolved environment.
func HostBindings(decl *EngineDeclaration) (*BindingSet, error) {
	return HostBindingsWithDomains(decl)
}

// HostBindingsWithDomains assembles the host's typed OAR bindings together with
// additional domain registration providers (for example, tool-property facts).
func HostBindingsWithDomains(decl *EngineDeclaration, extra ...DomainBindingProvider) (*BindingSet, error) {
	if decl == nil {
		return nil, fmt.Errorf("oar host bindings: nil engine declaration")
	}
	env, err := decl.Environment()
	if err != nil {
		return nil, err
	}
	regs, err := buildHostBindingRegistrations(decl, env, extra...)
	if err != nil {
		return nil, err
	}
	return assembleHostBindings(decl, env, regs)
}

func assembleHostBindings(
	decl *EngineDeclaration,
	env *oarcore.Environment,
	regs []BindingRegistration,
) (*BindingSet, error) {
	requiredFacts, requiredFactAnchors, requiredFns := requiredHostTargets(decl, env)
	return AssembleBindings(env, regs, AssemblyOptions{
		RequireComplete:     false,
		RequiredFacts:       requiredFacts,
		RequiredFactAnchors: requiredFactAnchors,
		RequiredFunctions:   requiredFns,
	})
}

// requiredHostTargets derives the required migrated bindings independently from decl and env.
// Every declared fact and function in the effective paintedwolf environment is required
// with zero exemptions; anchor-scoped facts require their exact applicable anchors.
func requiredHostTargets(
	decl *EngineDeclaration,
	env *oarcore.Environment,
) (requiredFacts []string, requiredFactAnchors map[string][]string, requiredFns []string) {
	requiredFactAnchors = make(map[string][]string)
	for _, f := range decl.HostFacts {
		if strings.TrimSpace(f.ReviewDetail) != "" {
			requiredFactAnchors[f.Name] = []string{AnchorToolRejected}
		}
	}
	for name := range env.Facts {
		if credentialAnchorScopedFacts[name] {
			requiredFactAnchors[name] = []string{AnchorCredentialAssignment}
		}
	}

	isPaintedWolf := isPaintedWolfHost(decl)
	hostPrefix := strings.TrimSpace(decl.Host) + "."
	for name := range env.Facts {
		if _, anchorScoped := requiredFactAnchors[name]; anchorScoped {
			continue
		}
		if !isPaintedWolf && hostPrefix != "." && strings.HasPrefix(name, hostPrefix) {
			continue
		}
		requiredFacts = append(requiredFacts, name)
	}
	sort.Strings(requiredFacts)

	for name := range env.Functions {
		if !isPaintedWolf && hostPrefix != "." && strings.HasPrefix(name, hostPrefix) {
			continue
		}
		requiredFns = append(requiredFns, name)
	}
	sort.Strings(requiredFns)
	return requiredFacts, requiredFactAnchors, requiredFns
}

func buildHostBindingRegistrations(
	decl *EngineDeclaration,
	env *oarcore.Environment,
	extra ...DomainBindingProvider,
) ([]BindingRegistration, error) {
	isPaintedWolf := isPaintedWolfHost(decl)
	var regs []BindingRegistration
	for _, b := range hostTypedDomainBindings {
		if !b.appliesToEnv(env, isPaintedWolf) {
			continue
		}
		regs = append(regs, b.registration)
	}
	reviewRegs, err := reviewDetailRegistrations(decl, env)
	if err != nil {
		return nil, err
	}
	regs = append(regs, reviewRegs...)
	if isPaintedWolf {
		regs = append(regs, invocationRecoveryRegistrations()...)
		regs = append(regs, socketReferenceRegistrations()...)
		regs = append(regs, diagnosticKnowledgeRegistrations()...)
		regs = append(regs, nextStepsRegistration())
		regs = append(regs, recoveryToolsDomainRegistrations()...)
		regs = append(regs, diagnosticProjectionRegistrations(decl, env)...)
	}
	for _, provider := range extra {
		if provider == nil {
			continue
		}
		more, err := provider(decl, env)
		if err != nil {
			return nil, err
		}
		regs = append(regs, more...)
	}
	if err := validateNoDuplicateProviderName(regs); err != nil {
		return nil, err
	}
	regs = append(regs, hostFunctionRegistrations(decl, env)...)
	return regs, nil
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
				Symbol:      ReviewDetailSourceSymbol,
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

// hostFunctionRegistrations binds the real domain implementations for core, standard-profile,
// and host observation functions. It never fabricates placeholder handlers from env.Functions.
func hostFunctionRegistrations(decl *EngineDeclaration, env *oarcore.Environment) []BindingRegistration {
	allAnchors := FactApplicability{AllApplicableAnchors: true}
	regs := []BindingRegistration{
		CallableBinding(
			NewFunctionKey[string, int64]("fire_count_of", oarcore.FunctionSig{Arg: oarcore.TypeString, Ret: oarcore.TypeInt}),
			FactSource{Symbol: "github.com/lycaon/lycaon/internal/oar.CounterStore", Kind: SourceEngineCounter, Description: "another rule's pre-occurrence fire counter"},
			allAnchors, AbsenceZeroDefault, AuthorityEngine,
			func(evalCtx EvaluationContext, ruleID string) (int64, error) {
				if evalCtx.CounterReader == nil {
					return 0, nil
				}
				return evalCtx.CounterReader(ruleID, CounterFire), nil
			},
		),
		CallableBinding(
			NewFunctionKey[string, int64]("breaker_count_of", oarcore.FunctionSig{Arg: oarcore.TypeString, Ret: oarcore.TypeInt}),
			FactSource{Symbol: "github.com/lycaon/lycaon/internal/oar.CounterStore", Kind: SourceEngineCounter, Description: "another rule's pre-occurrence breaker counter"},
			allAnchors, AbsenceZeroDefault, AuthorityEngine,
			func(evalCtx EvaluationContext, ruleID string) (int64, error) {
				if evalCtx.CounterReader == nil {
					return 0, nil
				}
				return evalCtx.CounterReader(ruleID, CounterBreaker), nil
			},
		),
	}
	if isPaintedWolfHost(decl) {
		regs = append(regs,
			CallableBinding(
				NewFunctionKey[string, string](oarcopy.HostFactNamespace+".tool_arg_string", oarcore.FunctionSig{Arg: oarcore.TypeString, Ret: oarcore.TypeString}),
				FactSource{Symbol: "github.com/lycaon/lycaon/internal/oar.EvalToolArgString", Kind: SourceTypedEvent, Description: "string tool argument accessor"},
				allAnchors, AbsenceZeroDefault, AuthorityAuthoritative,
				func(evalCtx EvaluationContext, key string) (string, error) {
					return EvalToolArgString(evalCtx.Guard, key), nil
				},
			),
			CallableBinding(
				NewFunctionKey[string, int64](oarcopy.HostFactNamespace+".tool_arg_int", oarcore.FunctionSig{Arg: oarcore.TypeString, Ret: oarcore.TypeInt}),
				FactSource{Symbol: "github.com/lycaon/lycaon/internal/oar.EvalToolArgInt", Kind: SourceTypedEvent, Description: "integer tool argument accessor"},
				allAnchors, AbsenceZeroDefault, AuthorityAuthoritative,
				func(evalCtx EvaluationContext, key string) (int64, error) {
					return EvalToolArgInt(evalCtx.Guard, key), nil
				},
			),
			CallableBinding(
				NewFunctionKey[string, bool](oarcopy.HostFactNamespace+".tool_arg_bool", oarcore.FunctionSig{Arg: oarcore.TypeString, Ret: oarcore.TypeBool}),
				FactSource{Symbol: "github.com/lycaon/lycaon/internal/oar.EvalToolArgBool", Kind: SourceTypedEvent, Description: "boolean tool argument accessor"},
				allAnchors, AbsenceZeroDefault, AuthorityAuthoritative,
				func(evalCtx EvaluationContext, key string) (bool, error) {
					return EvalToolArgBool(evalCtx.Guard, key), nil
				},
			),
		)
	}
	if env.Profiles[oarcopy.ProfileMCP] {
		regs = append(regs,
			CallableBinding(
				NewFunctionKey[string, bool]("mcp_field_bool", oarcore.FunctionSig{Arg: oarcore.TypeString, Ret: oarcore.TypeBool}),
				FactSource{Symbol: "github.com/lycaon/lycaon/internal/oar.mcpMember", Kind: SourceTypedEvent, Description: "boolean member of mcp_result"},
				allAnchors, AbsenceZeroDefault, AuthorityAuthoritative,
				func(evalCtx EvaluationContext, field string) (bool, error) {
					v, err := mcpMember[bool](evalCtx.Guard, field)
					if err != nil {
						return false, err
					}
					b, _ := v.(bool)
					return b, nil
				},
			),
			CallableBinding(
				NewFunctionKey[string, int64]("mcp_field_int", oarcore.FunctionSig{Arg: oarcore.TypeString, Ret: oarcore.TypeInt}),
				FactSource{Symbol: "github.com/lycaon/lycaon/internal/oar.mcpMember", Kind: SourceTypedEvent, Description: "integer member of mcp_result"},
				allAnchors, AbsenceZeroDefault, AuthorityAuthoritative,
				func(evalCtx EvaluationContext, field string) (int64, error) {
					v, err := mcpMember[int64](evalCtx.Guard, field)
					if err != nil {
						return 0, err
					}
					n, _ := v.(int64)
					return n, nil
				},
			),
		)
	}
	return regs
}

func computeReservedReviewFactNames(decl *EngineDeclaration) map[string]bool {
	if decl == nil {
		return nil
	}
	out := make(map[string]bool)
	for _, f := range decl.HostFacts {
		if strings.TrimSpace(f.ReviewDetail) != "" {
			out[f.Name] = true
		}
	}
	return out
}

func resolveHostBindingsOnce(d *EngineDeclaration) *resolvedHostBindings {
	bindings, err := HostBindings(d)
	return &resolvedHostBindings{
		set:            bindings,
		reservedReview: computeReservedReviewFactNames(d),
		err:            err,
	}
}

func (d *EngineDeclaration) resolvedHostBindings() *resolvedHostBindings {
	if d == nil {
		return &resolvedHostBindings{err: fmt.Errorf("oar host bindings: nil engine declaration")}
	}
	if d.resolved != nil {
		return d.resolved
	}
	if cached, ok := hostBindingsByDecl.Load(d); ok {
		return cached.(*resolvedHostBindings)
	}
	fresh := resolveHostBindingsOnce(d)
	actual, _ := hostBindingsByDecl.LoadOrStore(d, fresh)
	return actual.(*resolvedHostBindings)
}

func (d *EngineDeclaration) requireHostBindings() error {
	res := resolveHostBindingsOnce(d)
	if res.err != nil {
		return res.err
	}
	d.resolved = res
	return nil
}

// HostBindingSet returns the validated BindingSet for d, resolving and caching it once
// per effective EngineDeclaration across bundled, default, and custom paths.
func (d *EngineDeclaration) HostBindingSet() (*BindingSet, error) {
	res := d.resolvedHostBindings()
	return res.set, res.err
}

func reservedReviewFactNames(decl *EngineDeclaration) map[string]bool {
	if decl == nil {
		return nil
	}
	return decl.resolvedHostBindings().reservedReview
}

// publishTypedReviewFactsOnPublisher enforces the closed publication boundary for
// migrated review refusal facts directly on the occurrence's FactPublisher:
//   - Absent ReviewObservation leaves all review facts absent (zero default).
//   - Present ReviewObservation must be authenticated and match its declared source symbol,
//     applicable anchor, and declared OAR type; any failure is returned directly rather
//     than swallowed so OAR's error/diagnostic contract handles it.
func publishTypedReviewFactsOnPublisher(gc *GuardContext, pub *FactPublisher, reserved map[string]bool) error {
	if gc == nil {
		return nil
	}
	if gc.ReviewObservation == nil {
		return nil
	}
	if !gc.ReviewObservation.authenticated {
		return fmt.Errorf("oar review binding: unauthenticated review observation")
	}
	srcPub, err := pub.ForSource(gc.ReviewObservation.sourceSymbol)
	if err != nil {
		return fmt.Errorf("oar review binding: %w", err)
	}
	names := make([]string, 0, len(gc.ReviewObservation.values))
	for name := range gc.ReviewObservation.values {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := pub.publishBoundValue(name, gc.ReviewObservation.values[name], srcPub.sourceSymbol); err != nil {
			return fmt.Errorf("oar review binding: %w", err)
		}
	}
	_ = reserved
	return nil
}
