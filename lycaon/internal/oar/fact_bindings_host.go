package oar

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
)

// resolvedHostBindings is the immutable validated snapshot of one EngineDeclaration's
// host bindings and precomputed reserved review-fact set.
type resolvedHostBindings struct {
	set            *BindingSet
	reservedReview map[string]bool
	err            error
}

// hostBindingsInit is a declaration-owned single-flight initializer stored by pointer on
// EngineDeclaration so cloning the struct never copies a sync.Once and never inherits
// another declaration's snapshot (checked via decl pointer identity).
// It must be attached at the single-goroutine construction/load boundary before sharing d.
type hostBindingsInit struct {
	decl *EngineDeclaration
	once sync.Once
	res  *resolvedHostBindings
}

func (h *hostBindingsInit) get(build func() *resolvedHostBindings) *resolvedHostBindings {
	h.once.Do(func() {
		h.res = build()
	})
	return h.res
}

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
	regs = append(regs, hostFunctionRegistrations(env)...)
	return regs, nil
}

func engineIdentityRegistrations(env *oarcore.Environment) []BindingRegistration {
	allAnchors := FactApplicability{AllApplicableAnchors: true}
	counterSrc := FactSource{Symbol: "github.com/lycaon/lycaon/internal/oar.CounterStore", Kind: SourceEngineCounter}
	anchorSrc := FactSource{Symbol: "github.com/lycaon/lycaon/internal/oar.publishOccurrenceAnchor", Kind: SourceTypedEvent}
	rejectSrc := FactSource{Symbol: "github.com/lycaon/lycaon/internal/toolfeedback.ApplyToolRejectObservations", Kind: SourceTypedEvent}
	guardSrc := FactSource{Symbol: "github.com/lycaon/lycaon/internal/oar.GuardContext", Kind: SourceTypedEvent}

	candidates := []BindingRegistration{
		ScalarBinding(NewFactKey[int64]("fire_count", oarcore.TypeInt), counterSrc, allAnchors, CaptureEngineCounter, AbsenceZeroDefault, AuthorityEngine),
		ScalarBinding(NewFactKey[int64]("breaker_count", oarcore.TypeInt), counterSrc, allAnchors, CaptureEngineCounter, AbsenceZeroDefault, AuthorityEngine),
		ScalarBinding(NewFactKey[int64]("same_code_reject_run", oarcore.TypeInt), counterSrc, allAnchors, CaptureEngineCounter, AbsenceZeroDefault, AuthorityEngine),
		ScalarBinding(NewFactKey[int64]("same_call_run", oarcore.TypeInt), counterSrc, allAnchors, CaptureEngineCounter, AbsenceZeroDefault, AuthorityEngine),
		ScalarBinding(NewFactKey[string]("paintedwolf.anchor", oarcore.TypeString), anchorSrc, allAnchors, CaptureOccurrence, AbsenceZeroDefault, AuthorityEngine),
		ScalarBinding(NewFactKey[string]("paintedwolf.rejection_code", oarcore.TypeString), rejectSrc, allAnchors, CaptureOccurrence, AbsenceZeroDefault, AuthorityEngine),
		ScalarBinding(NewFactKey[string]("paintedwolf.session_role", oarcore.TypeString), guardSrc, allAnchors, CaptureOccurrence, AbsenceZeroDefault, AuthorityEngine),
		ScalarBinding(NewFactKey[string]("paintedwolf.tool_profile", oarcore.TypeString), guardSrc, allAnchors, CaptureOccurrence, AbsenceZeroDefault, AuthorityEngine),
		ScalarBinding(NewFactKey[string]("paintedwolf.session_posture", oarcore.TypeString), guardSrc, allAnchors, CaptureOccurrence, AbsenceZeroDefault, AuthorityEngine),
		ScalarBinding(NewFactKey[string]("paintedwolf.principal", oarcore.TypeString), guardSrc, allAnchors, CaptureOccurrence, AbsenceZeroDefault, AuthorityEngine),
		ScalarBinding(NewFactKey[[]string]("paintedwolf.principal_roles", oarcore.TypeListString), guardSrc, allAnchors, CaptureOccurrence, AbsenceZeroDefault, AuthorityEngine),
		ScalarBinding(NewFactKey[int64]("paintedwolf.credential_decisions", oarcore.TypeInt), counterSrc, allAnchors, CaptureEngineCounter, AbsenceZeroDefault, AuthorityEngine),
	}
	out := make([]BindingRegistration, 0, len(candidates))
	for _, reg := range candidates {
		if _, ok := env.Facts[reg.Name]; !ok {
			continue
		}
		out = append(out, reg)
	}
	return out
}

// typedReviewDetailBinding pairs one compiled FactKey[T] registration (never copied from
// env.Facts) with a typed publish closure that writes through PublishFact[T] using that
// exact same key.
type typedReviewDetailBinding struct {
	registration BindingRegistration
	publish      func(sp *SourcePublisher, raw any) error
}

func bindReviewDetail[T any](
	detailKey string,
	key FactKey[T],
	extract func(raw any) (T, bool),
) typedReviewDetailBinding {
	src := FactSource{
		Symbol:      ReviewDetailSourceSymbol,
		Kind:        SourceReviewDetail,
		Description: fmt.Sprintf("review refusal detail %q", detailKey),
	}
	app := FactApplicability{Anchors: []string{AnchorToolRejected}}
	return typedReviewDetailBinding{
		registration: ScalarBinding(key, src, app, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		publish: func(sp *SourcePublisher, raw any) error {
			val, ok := extract(raw)
			if !ok {
				return fmt.Errorf("oar binding %s: value of type %T does not match declared type %s", key.Name, raw, key.Type)
			}
			return PublishFact(sp, key, val)
		},
	}
}

func extractReviewString(raw any) (string, bool) {
	v, ok := raw.(string)
	return v, ok
}

func extractReviewStringList(raw any) ([]string, bool) {
	v, ok := raw.([]string)
	return v, ok
}

func extractReviewInt(raw any) (int64, bool) {
	switch v := raw.(type) {
	case int:
		return int64(v), true
	case int64:
		return v, true
	default:
		return 0, false
	}
}

// shippedReviewDetailBindings binds the compiled review refusal facts with their exact
// declared FactKey[T] shared between registration and publication.
var shippedReviewDetailBindings = map[string]typedReviewDetailBinding{
	"paintedwolf.review_reason":            bindReviewDetail("reason", NewFactKey[string]("paintedwolf.review_reason", oarcore.TypeString), extractReviewString),
	"paintedwolf.review_expected_call":     bindReviewDetail("expected_call", NewFactKey[string]("paintedwolf.review_expected_call", oarcore.TypeString), extractReviewString),
	"paintedwolf.review_unknown_groups":    bindReviewDetail("unknown_groups", NewFactKey[[]string]("paintedwolf.review_unknown_groups", oarcore.TypeListString), extractReviewStringList),
	"paintedwolf.review_scan_id_groups":    bindReviewDetail("scan_id_groups", NewFactKey[[]string]("paintedwolf.review_scan_id_groups", oarcore.TypeListString), extractReviewStringList),
	"paintedwolf.review_empty_set_asides":  bindReviewDetail("empty_set_asides", NewFactKey[[]string]("paintedwolf.review_empty_set_asides", oarcore.TypeListString), extractReviewStringList),
	"paintedwolf.review_missing_reviewers": bindReviewDetail("missing_reviewers", NewFactKey[[]string]("paintedwolf.review_missing_reviewers", oarcore.TypeListString), extractReviewStringList),
	"paintedwolf.review_uncited_reviewers": bindReviewDetail("uncited_reviewers", NewFactKey[[]string]("paintedwolf.review_uncited_reviewers", oarcore.TypeListString), extractReviewStringList),
	"paintedwolf.review_ungrounded_sample": bindReviewDetail("ungrounded_sample", NewFactKey[[]string]("paintedwolf.review_ungrounded_sample", oarcore.TypeListString), extractReviewStringList),
	"paintedwolf.review_observed_handles":  bindReviewDetail("observed_handles", NewFactKey[[]string]("paintedwolf.review_observed_handles", oarcore.TypeListString), extractReviewStringList),
	"paintedwolf.review_attempt":           bindReviewDetail("attempt", NewFactKey[int64]("paintedwolf.review_attempt", oarcore.TypeInt), extractReviewInt),
	"paintedwolf.review_iteration_cap":     bindReviewDetail("iteration_cap", NewFactKey[int64]("paintedwolf.review_iteration_cap", oarcore.TypeInt), extractReviewInt),
	"paintedwolf.review_terminal_value":    bindReviewDetail("terminal_value", NewFactKey[string]("paintedwolf.review_terminal_value", oarcore.TypeString), extractReviewString),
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
		if typed, ok := shippedReviewDetailBindings[f.Name]; ok {
			out = append(out, typed.registration)
			continue
		}
		// Dynamic custom-declaration review detail extension.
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
		set:            bindings,
		reservedReview: computeReservedReviewFactNames(d),
		err:            err,
	}
}

// attachBindingCache initializes the declaration-scoped single-flight cache.
// Callers must invoke it only at single-goroutine construction/load boundaries before
// sharing d across goroutines.
func (d *EngineDeclaration) attachBindingCache() {
	if d == nil {
		return
	}
	if d.bindingCache == nil || d.bindingCache.decl != d {
		d.bindingCache = &hostBindingsInit{decl: d}
	}
}

// ResolveHostBindings binds and validates host bindings once on d. Call before
// sharing a shallow-copied or directly constructed EngineDeclaration across goroutines.
func (d *EngineDeclaration) ResolveHostBindings() (*BindingSet, error) {
	if d == nil {
		return nil, fmt.Errorf("oar host bindings: nil engine declaration")
	}
	d.attachBindingCache()
	res := d.resolvedHostBindings()
	return res.set, res.err
}

func (d *EngineDeclaration) resolvedHostBindings() *resolvedHostBindings {
	if d == nil {
		return &resolvedHostBindings{err: fmt.Errorf("oar host bindings: nil engine declaration")}
	}
	if c := d.bindingCache; c != nil && c.decl == d {
		return c.get(func() *resolvedHostBindings {
			return resolveHostBindingsOnce(d)
		})
	}
	// Shallow-copied or raw struct-literal declaration without ResolveHostBindings:
	// compute without mutating d, inheriting another declaration's snapshot, or retaining globally.
	return resolveHostBindingsOnce(d)
}

func (d *EngineDeclaration) requireHostBindings() error {
	_, err := d.ResolveHostBindings()
	return err
}

// HostBindingSet returns the validated BindingSet for d, resolving once per initialized
// EngineDeclaration without retaining dropped declarations in any process-global map.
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
		raw := gc.ReviewObservation.values[name]
		var pubErr error
		if typed, ok := shippedReviewDetailBindings[name]; ok {
			pubErr = typed.publish(srcPub, raw)
		} else {
			pubErr = pub.publishBoundValue(name, raw, srcPub.sourceSymbol)
		}
		if pubErr != nil {
			return fmt.Errorf("oar review binding: %w", pubErr)
		}
	}
	if err := pub.ValidateRequired(); err != nil {
		return fmt.Errorf("oar review binding: %w", err)
	}
	for name, val := range pub.Project() {
		out[name] = val
	}
	return nil
}
