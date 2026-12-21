package oar

import (
	"context"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/hostsyntax"
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

func decisionFromRule(ctx context.Context, r *Rule, gc *GuardContext, data map[string]any) Decision {
	if data == nil {
		data = rejectDataFor(gc, r.ID)
	}
	facts := activation(gc)
	var nextStepsErr error
	var stepCalls []toolreach.Call
	if bindsNextSteps(r) {
		steps := ResolveNextSteps(ctx, r, gc)
		nextStepsErr = steps.Err
		facts[NextStepsFact] = steps.Text
		if len(steps.Calls) > 0 {
			stepCalls = steps.Calls
			data = maps.Clone(data)
			if data == nil {
				data = map[string]any{}
			}
			data[api.ToolFeedbackNextCalls] = steps.Calls
		}
	}
	observing := pongoplain.ObservingOutput(ctx)
	renderedCopy, emittedBindings := renderRuleCopy(r, facts, observing)
	var emittedValues map[string][]hostsyntax.Encoded
	if observing && len(emittedBindings) > 0 {
		emittedValues = resolveRuleEmittedValues(emittedBindings, gc, data, stepCalls)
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
	emittedBindings map[string][]string,
	gc *GuardContext,
	data map[string]any,
	stepCalls []toolreach.Call,
) map[string][]hostsyntax.Encoded {
	var obsData map[string]any
	if gc != nil {
		obsData = gc.ObservationData
	}
	var out map[string][]hostsyntax.Encoded
	for field, bindings := range emittedBindings {
		var vals []hostsyntax.Encoded
		for _, name := range bindings {
			if name == NextStepsFact {
				for _, call := range stepCalls {
					vals = append(vals, call.Text())
				}
				continue
			}
			bare := strings.TrimPrefix(strings.TrimSpace(name), oarcopy.HostFactNamespace+".")
			raw, ok := lookupRawBinding(obsData, name, bare)
			if !ok {
				raw, ok = lookupRawBinding(data, name, bare)
			}
			if !ok {
				continue
			}
			switch typed := raw.(type) {
			case hostsyntax.Encoded:
				vals = append(vals, typed)
			case []hostsyntax.Shell:
				for _, item := range typed {
					vals = append(vals, item)
				}
			}
		}
		if len(vals) > 0 {
			if out == nil {
				out = map[string][]hostsyntax.Encoded{}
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
