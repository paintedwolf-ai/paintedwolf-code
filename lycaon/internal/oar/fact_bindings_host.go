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
	set                  *BindingSet
	reservedReview       map[string]bool
	reservedToolProperty map[string]bool
	err                  error
}

var hostBindingsByDecl sync.Map // map[*EngineDeclaration]*resolvedHostBindings

// ReviewDetailSourceSymbol is the compiled producer symbol bound to declared review refusal facts.
const ReviewDetailSourceSymbol = "github.com/lycaon/lycaon/internal/workflow/review.rejectSubmitVerdict"

// HostBindings assembles and validates the host's typed OAR bindings against decl.
// Required facts and functions are derived independently from decl and its resolved
// environment (never from the registration slice itself), covering:
//   - all engine-maintained core counters and occurrence identity facts across all anchors,
//   - all review_detail-annotated host facts at AnchorToolRejected, and
//   - every observation function declared in the resolved environment.
func HostBindings(decl *EngineDeclaration) (*BindingSet, error) {
	if decl == nil {
		return nil, fmt.Errorf("oar host bindings: nil engine declaration")
	}
	env, err := decl.Environment()
	if err != nil {
		return nil, err
	}
	regs, err := buildHostBindingRegistrations(decl, env)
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
func requiredHostTargets(
	decl *EngineDeclaration,
	env *oarcore.Environment,
) (requiredFacts []string, requiredFactAnchors map[string][]string, requiredFns []string) {
	factSet := map[string]bool{}
	for name := range env.Facts {
		if oarcore.IsEngineMaintained(name) || occurrenceIdentityFacts[name] {
			factSet[name] = true
		}
	}
	for _, f := range decl.HostFacts {
		if strings.TrimSpace(f.ToolProperty) != "" {
			factSet[f.Name] = true
		}
	}
	for name := range factSet {
		requiredFacts = append(requiredFacts, name)
	}
	sort.Strings(requiredFacts)

	requiredFactAnchors = make(map[string][]string)
	for _, f := range decl.HostFacts {
		if strings.TrimSpace(f.ReviewDetail) != "" {
			requiredFactAnchors[f.Name] = []string{AnchorToolRejected}
		}
	}

	for name := range env.Functions {
		requiredFns = append(requiredFns, name)
	}
	sort.Strings(requiredFns)
	return requiredFacts, requiredFactAnchors, requiredFns
}

func buildHostBindingRegistrations(
	decl *EngineDeclaration,
	env *oarcore.Environment,
) ([]BindingRegistration, error) {
	var regs []BindingRegistration
	regs = append(regs, engineIdentityRegistrations(env)...)
	reviewRegs, err := reviewDetailRegistrations(decl, env)
	if err != nil {
		return nil, err
	}
	regs = append(regs, reviewRegs...)
	toolPropRegs, err := toolPropertyRegistrations(decl, env)
	if err != nil {
		return nil, err
	}
	regs = append(regs, toolPropRegs...)
	regs = append(regs, hostFunctionRegistrations(env)...)
	return regs, nil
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
func hostFunctionRegistrations(env *oarcore.Environment) []BindingRegistration {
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
		set:                  bindings,
		reservedReview:       computeReservedReviewFactNames(d),
		reservedToolProperty: computeReservedToolPropertyFactNames(d),
		err:                  err,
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

// publishTypedReviewFacts enforces the closed publication boundary for migrated review
// refusal facts using the evaluation's captured EngineDeclaration:
//   - Any preexisting or generic value for a reserved review fact is unconditionally
//     cleared.
//   - Absent ReviewObservation leaves all review facts explicitly absent (zero default).
//   - Present ReviewObservation must be authenticated and match its declared source symbol,
//     applicable anchor, and declared OAR type; any failure is returned directly rather
//     than swallowed so OAR's error/diagnostic contract handles it.
func publishTypedReviewFacts(gc *GuardContext, decl *EngineDeclaration, reserved map[string]bool, out map[string]any) error {
	if gc == nil {
		return nil
	}
	for name := range reserved {
		delete(out, name)
	}
	if gc.ReviewObservation == nil {
		return nil
	}
	if !gc.ReviewObservation.authenticated {
		return fmt.Errorf("oar review binding: unauthenticated review observation")
	}
	if decl == nil {
		return fmt.Errorf("oar review binding: nil captured engine declaration")
	}
	bindings, err := decl.HostBindingSet()
	if err != nil {
		return fmt.Errorf("oar review binding: %w", err)
	}
	pub, err := bindings.NewPublisher(EvaluationContext{
		Anchor:      gc.Anchor,
		SessionRole: gc.Session.Role,
		Guard:       gc,
	})
	if err != nil {
		return fmt.Errorf("oar review binding: %w", err)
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
	for name, val := range pub.Project() {
		out[name] = val
	}
	return nil
}
