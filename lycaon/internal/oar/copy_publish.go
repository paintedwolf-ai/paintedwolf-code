package oar

import (
	"context"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/hostsyntax"
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/pkg/api"
)

func decisionFromRule(ctx context.Context, r *Rule, gc *GuardContext, data map[string]any) (Decision, error) {
	if data == nil {
		data = rejectDataFor(gc, r.ID)
	}
	facts, err := ProjectActivation(gc)
	if err != nil {
		return Decision{}, err
	}
	var nextStepsErr error
	var stepSpans []pongoplain.EmittedValue
	if bindsNextSteps(r) {
		steps := ResolveNextSteps(ctx, r, gc)
		nextStepsErr = steps.Err
		facts[NextStepsFact] = steps.Text
		stepSpans = steps.CallSpans
		if len(steps.Calls) > 0 {
			data = maps.Clone(data)
			if data == nil {
				data = map[string]any{}
			}
			data[api.ToolFeedbackNextCalls] = steps.Calls
		}
	}
	observing := pongoplain.ObservingOutput(ctx)
	var renderedCopy map[string]string
	var emittedValues map[string][]pongoplain.EmittedValue
	var emittedDynamic map[string][]pongoplain.ByteSpan
	if observing {
		var emittedBindings map[string][]oarcore.EmittedBinding
		renderedCopy, emittedBindings = renderRuleCopy(r, facts, true)
		emittedDynamic = copyDynamicSpans(renderedCopy, emittedBindings)
		if len(emittedBindings) > 0 {
			emittedValues = resolveRuleEmittedValues(renderedCopy, emittedBindings, facts, gc, data, stepSpans)
		}
	} else {
		renderedCopy = RenderRuleCopy(r, facts)
	}
	decision := Decision{
		Effect:                  r.Effect,
		Code:                    r.Code,
		Category:                r.Category,
		Emit:                    r.Emit,
		ReadsList:               r.ReadsList,
		Rule:                    r.Qualified(),
		Data:                    data,
		OnFire:                  append([]OnFireAction(nil), r.OnFire...),
		Copy:                    renderedCopy,
		EmittedCopyValues:       emittedValues,
		EmittedCopyDynamicSpans: emittedDynamic,
		NextStepsErr:            nextStepsErr,
	}
	decision.Code = decision.RaisedCode()
	return decision, nil
}

// errorBlockDecision builds a fail_closed or substitute-rule block decision when
// rule evaluation or fact publication failed, without evaluating a partial activation.
// When activation fails, Copy is omitted rather than rendered from partial facts.
func errorBlockDecision(r *Rule, gc *GuardContext, data map[string]any) Decision {
	if data == nil {
		data = rejectDataFor(gc, r.ID)
	}
	var renderedCopy map[string]string
	if facts, err := ProjectActivation(gc); err == nil {
		renderedCopy = RenderRuleCopy(r, facts)
	}
	decision := Decision{
		Effect:    r.Effect,
		Code:      r.Code,
		Category:  r.Category,
		Emit:      r.Emit,
		ReadsList: r.ReadsList,
		Rule:      r.Qualified(),
		Data:      data,
		OnFire:    append([]OnFireAction(nil), r.OnFire...),
		Copy:      renderedCopy,
	}
	decision.Code = decision.RaisedCode()
	return decision
}

func copyDynamicSpans(renderedCopy map[string]string, emittedBindings map[string][]oarcore.EmittedBinding) map[string][]pongoplain.ByteSpan {
	if len(renderedCopy) == 0 {
		return nil
	}
	out := make(map[string][]pongoplain.ByteSpan, len(renderedCopy))
	for field := range renderedCopy {
		bindings := emittedBindings[field]
		var spans []pongoplain.ByteSpan
		for _, b := range bindings {
			if b.End > b.Start {
				spans = append(spans, pongoplain.ByteSpan{Start: b.Start, End: b.End})
			}
		}
		out[field] = spans
	}
	return out
}

// occurrenceIdentityFacts are facts the occurrence itself establishes: rejection
// identity, caller, role, profile, posture, anchor and counters. Occurrence data
// never supplies them, so it never gives them executable provenance either.
var occurrenceIdentityFacts = map[string]bool{
	KeyRejectionCode.Name: true, KeyPrincipal.Name: true, KeyPrincipalRoles.Name: true,
	KeySessionRole.Name: true, KeyToolProfile.Name: true, KeySessionPosture.Name: true,
	KeyAnchor.Name: true, KeyCredentialDecisions.Name: true,
}

func resolveRuleEmittedValues(
	renderedCopy map[string]string,
	emittedBindings map[string][]oarcore.EmittedBinding,
	facts map[string]any,
	gc *GuardContext,
	data map[string]any,
	stepSpans []pongoplain.EmittedValue,
) map[string][]pongoplain.EmittedValue {
	var obsData map[string]any
	var published map[string]any
	if gc != nil {
		obsData = gc.ObservationData
		published = gc.Published
	}
	var out map[string][]pongoplain.EmittedValue
	for field, bindings := range emittedBindings {
		rendered := renderedCopy[field]
		var vals []pongoplain.EmittedValue
		for _, binding := range bindings {
			if binding.Start < 0 || binding.End <= binding.Start || binding.End > len(rendered) {
				continue
			}
			if binding.Name == NextStepsFact {
				for _, s := range stepSpans {
					start := binding.Start + s.Start
					end := binding.Start + s.End
					if start >= binding.Start && end <= binding.End && rendered[start:end] == s.Value.String() {
						vals = append(vals, pongoplain.EmittedValue{
							Start: start,
							End:   end,
							Value: s.Value,
						})
					}
				}
				continue
			}
			// Never confer executable provenance from occurrence identity facts
			// or raw gc.Published keys (even when their text collides with a
			// sealed value in ObservationData or reject data).
			if occurrenceIdentityFacts[binding.Name] {
				continue
			}
			if _, fromPublished := published[binding.Name]; fromPublished {
				continue
			}
			bare := strings.TrimPrefix(strings.TrimSpace(binding.Name), oarcopy.HostFactNamespace+".")
			raw, ok := gc.RecoveryCall(binding.Name)
			if !ok {
				raw, ok = lookupRawBinding(obsData, binding.Name, bare)
			}
			if !ok {
				raw, ok = lookupRawBinding(data, binding.Name, bare)
			}
			if !ok {
				continue
			}
			// If a typed host fact in activation(gc) overwrote facts[binding.Name]
			// with a value that differs from the raw sealed binding, do not
			// transfer provenance across the collision.
			actual, hasActual := facts[binding.Name]
			if !hasActual {
				continue
			}
			switch typed := raw.(type) {
			case hostsyntax.Encoded:
				want := typed.String()
				actualStr, ok := encodedOrString(actual)
				if !ok || actualStr != want || rendered[binding.Start:binding.End] != want {
					continue
				}
				vals = append(vals, pongoplain.EmittedValue{
					Start: binding.Start,
					End:   binding.End,
					Value: typed,
				})
			case []hostsyntax.Shell:
				if len(binding.Elements) != len(typed) {
					continue
				}
				actualSlice, ok := shellSliceStrings(actual)
				if !ok || len(actualSlice) != len(typed) {
					continue
				}
				matched := true
				for i, item := range typed {
					el := binding.Elements[i]
					if actualSlice[i] != item.String() || el.Start < binding.Start || el.End <= el.Start || el.End > binding.End || rendered[el.Start:el.End] != item.String() {
						matched = false
						break
					}
				}
				if !matched {
					continue
				}
				for i, item := range typed {
					el := binding.Elements[i]
					vals = append(vals, pongoplain.EmittedValue{
						Start: el.Start,
						End:   el.End,
						Value: item,
					})
				}
			}
		}
		if len(vals) > 0 {
			if out == nil {
				out = map[string][]pongoplain.EmittedValue{}
			}
			out[field] = vals
		}
	}
	return out
}

func encodedOrString(v any) (string, bool) {
	switch x := v.(type) {
	case hostsyntax.Encoded:
		return x.String(), true
	case string:
		return x, true
	default:
		return "", false
	}
}

func shellSliceStrings(v any) ([]string, bool) {
	switch x := v.(type) {
	case []hostsyntax.Shell:
		out := make([]string, len(x))
		for i, s := range x {
			out[i] = s.String()
		}
		return out, true
	case []string:
		return x, true
	default:
		return nil, false
	}
}

func lookupRawBinding(src map[string]any, name, bare string) (any, bool) {
	if len(src) == 0 {
		return nil, false
	}
	if raw, ok := src[name]; ok {
		return raw, true
	}
	if bare != name {
		if raw, ok := src[bare]; ok {
			return raw, true
		}
	}
	return nil, false
}
