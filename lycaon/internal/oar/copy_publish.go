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

func decisionFromRule(ctx context.Context, r *Rule, gc *GuardContext, data map[string]any) Decision {
	if data == nil {
		data = rejectDataFor(gc, r.ID)
	}
	facts := activation(gc)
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
	if observing {
		var emittedBindings map[string][]oarcore.EmittedBinding
		renderedCopy, emittedBindings = renderRuleCopy(r, facts, true)
		if len(emittedBindings) > 0 {
			emittedValues = resolveRuleEmittedValues(emittedBindings, gc, data, stepSpans)
		}
	} else {
		renderedCopy = RenderRuleCopy(r, facts)
	}
	return Decision{
		Effect:            r.Effect,
		Code:              r.ID,
		Category:          r.Category,
		Emit:              r.Emit,
		Rule:              r.Qualified(),
		Data:              data,
		OnFire:            append([]OnFireAction(nil), r.OnFire...),
		Copy:              renderedCopy,
		EmittedCopyValues: emittedValues,

		NextStepsErr: nextStepsErr,
	}
}

func resolveRuleEmittedValues(
	emittedBindings map[string][]oarcore.EmittedBinding,
	gc *GuardContext,
	data map[string]any,
	stepSpans []pongoplain.EmittedValue,
) map[string][]pongoplain.EmittedValue {
	var obsData map[string]any
	if gc != nil {
		obsData = gc.ObservationData
	}
	var out map[string][]pongoplain.EmittedValue
	for field, bindings := range emittedBindings {
		var vals []pongoplain.EmittedValue
		for _, binding := range bindings {
			if binding.Name == NextStepsFact {
				for _, s := range stepSpans {
					vals = append(vals, pongoplain.EmittedValue{
						Start: binding.Start + s.Start,
						End:   binding.Start + s.End,
						Value: s.Value,
					})
				}
				continue
			}
			bare := strings.TrimPrefix(strings.TrimSpace(binding.Name), oarcopy.HostFactNamespace+".")
			raw, ok := lookupRawBinding(obsData, binding.Name, bare)
			if !ok {
				raw, ok = lookupRawBinding(data, binding.Name, bare)
			}
			if !ok {
				continue
			}
			switch typed := raw.(type) {
			case hostsyntax.Encoded:
				vals = append(vals, pongoplain.EmittedValue{
					Start: binding.Start,
					End:   binding.End,
					Value: typed,
				})
			case []hostsyntax.Shell:
				if len(binding.Elements) != len(typed) {
					continue
				}
				for i, item := range typed {
					el := binding.Elements[i]
					if el.End > el.Start {
						vals = append(vals, pongoplain.EmittedValue{
							Start: el.Start,
							End:   el.End,
							Value: item,
						})
					}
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
