package oar

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
)

// SupportedSpecVersion is the only accepted major.minor for a rule's oar marker.
const SupportedSpecVersion = "1.0"

// evalHolder holds runtime state for one anchor occurrence.
type evalHolder struct {
	gc          *GuardContext
	counters    *CounterStore
	rules       *RuleSet
	currentRule *Rule
	decl        *EngineDeclaration
	// snapshot precedes this occurrence's side-effects ([OAR-FIRE-5]).
	snapshot map[string]map[CounterKind]int64
	// cachedAct reuses the occurrence's projected activation map across
	// non-detector rules while lazy provider state is unchanged.
	cachedAct      map[string]any
	cachedGC       *GuardContext
	cachedDecl     *EngineDeclaration
	cachedAnchor   string
	cachedLazyVer  uint64
	cachedObsFuncs map[string]func(any) (any, error)
}

func newEvalHolder(gc *GuardContext, rules *RuleSet, counters *CounterStore) *evalHolder {
	return newEvalHolderWithDecl(gc, rules, counters, gc.effectiveDeclaration())
}

func newEvalHolderWithDecl(gc *GuardContext, rules *RuleSet, counters *CounterStore, decl *EngineDeclaration) *evalHolder {
	h := &evalHolder{}
	h.gc = gc
	h.rules = rules
	h.counters = counters
	h.decl = decl
	if gc != nil {
		gc.CaptureDeclaration(decl)
	}
	if gc != nil && counters != nil {
		h.beginOccurrence(counters, gc.Session.SessionID)
	}
	return h
}

func (h *evalHolder) set(gc *GuardContext) { h.gc = gc }
func (h *evalHolder) get() *GuardContext   { return h.gc }

func (h *evalHolder) obsFuncs() map[string]func(any) (any, error) {
	if h == nil {
		return specObservationFuncs(nil)
	}
	if h.cachedObsFuncs == nil {
		h.cachedObsFuncs = specObservationFuncs(h)
	}
	return h.cachedObsFuncs
}

func (h *evalHolder) activationFor(gc *GuardContext, decl *EngineDeclaration, isDetector bool) (map[string]any, error) {
	if isDetector || h == nil {
		return activationWithDeclaration(gc, decl)
	}
	anchor := ""
	var lazyVer uint64
	if gc != nil {
		anchor = gc.Anchor
		lazyVer = gc.lazyVersion()
	}
	if h.cachedAct != nil && h.cachedGC == gc && h.cachedDecl == decl && h.cachedAnchor == anchor && h.cachedLazyVer == lazyVer {
		if gc != nil {
			h.cachedAct["fire_count"] = gc.Counters.FireCount
			h.cachedAct["breaker_count"] = gc.Counters.BreakerCount
		}
		return h.cachedAct, nil
	}
	act, err := activationWithDeclaration(gc, decl)
	if err != nil {
		return nil, err
	}
	h.cachedAct = act
	h.cachedGC = gc
	h.cachedDecl = decl
	h.cachedAnchor = anchor
	h.cachedLazyVer = lazyVer
	return act, nil
}

func (h *evalHolder) setCurrentRule(r *Rule) {
	if h != nil {
		h.currentRule = r
	}
}

func (h *evalHolder) beginOccurrence(store *CounterStore, sessionID string) {
	if h == nil {
		return
	}
	h.snapshot = store.CloneSession(sessionID)
}

func (h *evalHolder) getCounter(sessionID, key string, kind CounterKind) int64 {
	if h != nil && h.snapshot != nil {
		if m, ok := h.snapshot[key]; ok {
			return m[kind]
		}
		return 0
	}
	if h == nil {
		return 0
	}
	store := h.counters
	if store == nil {
		return 0
	}
	return store.Get(sessionID, key, kind)
}

// counterKeyFor keys a rule's counters by its identity; the store adds the
// session ([OAR-FIRE-4]).
func counterKeyFor(r *Rule, _ *GuardContext) string {
	if r == nil {
		return ""
	}
	return r.Qualified()
}

// counterOf reads another rule's counter, named by id in the reading rule's
// namespace, from the pre-occurrence snapshot ([OAR-FIRE-5], [OAR-FIRE-6]).
func (h *evalHolder) counterOf(id string, kind CounterKind) int64 {
	if h == nil || h.gc == nil || h.currentRule == nil {
		return 0
	}
	return h.getCounter(h.gc.Session.SessionID, oarcore.Identity(h.currentRule.Namespace, id), kind)
}

func specObservationFuncs(holder *evalHolder) map[string]func(any) (any, error) {
	var decl *EngineDeclaration
	if holder != nil && holder.decl != nil {
		decl = holder.decl
	} else {
		decl = InstalledEngineDeclaration()
	}
	var bindings *BindingSet
	if decl != nil {
		bindings, _ = decl.HostBindingSet()
	}
	out := make(map[string]func(any) (any, error), len(observationFns))
	for _, f := range observationFns {
		fn := f
		name := publishedName(fn.name, fn.tier)
		out[name] = func(arg any) (any, error) {
			gc := holder.get()
			if gc != nil && gc.FromScenario && gc.Published != nil {
				if v, ok := gc.Published[name]; ok {
					return v, nil
				}
			}
			s, ok := arg.(string)
			if !ok {
				return zeroForFactType(fn.ret), nil
			}
			if bindings != nil && len(bindings.FunctionBindings(name)) > 0 {
				var anchor, role string
				if gc != nil {
					anchor = gc.Anchor
					role = gc.SessionRole()
				}
				return bindings.CallFunction(name, EvaluationContext{
					Anchor:        anchor,
					SessionRole:   role,
					Guard:         gc,
					CounterReader: holder.counterOf,
				}, s)
			}
			return fn.bind(holder, s)
		}
	}
	return out
}

func publishedName(name string, tier FactTier) string {
	if tier == FactTierHost {
		return oarcopy.HostFactNamespace + "." + name
	}
	return name
}

func zeroForFactType(t oarcore.FactType) any {
	switch t {
	case oarcore.TypeString:
		return ""
	case oarcore.TypeInt:
		return int64(0)
	default:
		return false
	}
}

// EvaluateCondition evaluates a standalone condition.
func EvaluateCondition(when string, gc *GuardContext) (bool, error) {
	ok, _, err := evalCondition(newEvalHolder(gc, nil, nil), when, gc, nil, false)
	return ok, err
}

// conditionInputs stays on the evaluation stack. Observation must use precisely
// the condition and activation that decided this branch, including detector-local
// projections that must never enter the occurrence cache.
type conditionInputs struct {
	rule       *oarcore.Rule
	activation map[string]any
	functions  map[string]func(any) (any, error)
}

func evalCondition(holder *evalHolder, when string, gc *GuardContext, compiled *oarcore.Rule, detector bool) (bool, conditionInputs, error) {
	var inputs conditionInputs
	if compiled == nil && strings.TrimSpace(when) == "" {
		return true, inputs, nil
	}
	holder.set(gc)
	decl := holder.decl
	if decl == nil {
		decl = gc.effectiveDeclaration()
	}
	var err error
	if compiled == nil {
		env, envErr := capabilityEnvironment(decl)
		if envErr != nil {
			return false, inputs, envErr
		}
		inputs.activation, err = activationWithDeclaration(gc, decl)
		if err == nil {
			compiled, err = oarcore.CompileCondition(when, env)
		}
	} else {
		inputs.activation, err = holder.activationFor(gc, decl, detector)
	}
	if err != nil {
		return false, inputs, err
	}
	inputs.rule = compiled
	inputs.functions = holder.obsFuncs()
	ok, err := compiled.EvaluateCondition(inputs.activation, inputs.functions)
	return ok, inputs, err
}

func capabilityEnvironment(cap *EngineDeclaration) (*oarcore.Environment, error) {
	return cap.Environment()
}

func evalRuleWhen(ctx context.Context, holder *evalHolder, r *Rule, gc *GuardContext) (bool, error) {
	if r == nil {
		return true, nil
	}
	ok, inputs, err := evalCondition(holder, r.When, gc, r.document, r.Kind == KindDetector)
	switch {
	case err == nil && strings.TrimSpace(r.When) != "":
		recorder := selectRuleRecorder(ctx, ActiveRuleBranchRecorder.Load())
		recordRuleBranch(recorder, r.Qualified(), "when", -1, gc, ok)
		observeRuleCondition(recorder, r.Qualified(), "when", r.When, inputs, gc, ok)
	case err != nil:
		recorder := selectRuleRecorder(ctx, ActiveRuleBranchRecorder.Load())
		observeRuleError(recorder, r.Qualified(), "when", r.When, strings.TrimSpace(r.OnError) != "", gc, err)
	}
	return ok, err
}

// EvalPathOutsideScope is the path_outside_scope observation for a tool.
func EvalPathOutsideScope(gc *GuardContext, tool string) bool {
	if gc == nil {
		return false
	}
	if gc.Access.PathOutsideScopeByTool != nil {
		if v, ok := gc.Access.PathOutsideScopeByTool[tool]; ok {
			return v
		}
	}
	if tool == gc.Invocation.Tool {
		return gc.Access.PathOutsideScope
	}
	return false
}

// Typed argument accessors return zero for absent or mismatched types.
func EvalToolArgString(gc *GuardContext, key string) string {
	if gc == nil {
		return ""
	}
	s, _ := gc.Invocation.ToolArgs[key].(string)
	return s
}

func EvalToolArgInt(gc *GuardContext, key string) int64 {
	if gc == nil {
		return 0
	}
	switch v := gc.Invocation.ToolArgs[key].(type) {
	case int:
		return int64(v)
	case int64:
		return v
	case float64:
		// Decoded floats count as integers only when they have no fractional part.
		if v == float64(int64(v)) {
			return int64(v)
		}
	}
	return 0
}

func EvalToolArgBool(gc *GuardContext, key string) bool {
	if gc == nil {
		return false
	}
	b, _ := gc.Invocation.ToolArgs[key].(bool)
	return b
}

// FlowMatches reports whether pattern is an ordered subsequence of recent tool names.
func FlowMatches(recent, pattern []string) bool {
	if len(pattern) == 0 {
		return true
	}
	i := 0
	for _, name := range recent {
		if name == pattern[i] {
			i++
			if i == len(pattern) {
				return true
			}
		}
	}
	return false
}
