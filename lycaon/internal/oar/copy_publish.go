package oar

import (
	"context"
	"maps"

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
	if bindsNextSteps(r) {
		steps := ResolveNextSteps(ctx, r, gc)
		nextStepsErr = steps.Err
		facts[NextStepsFact] = steps.Text
		if len(steps.Calls) > 0 {
			data = maps.Clone(data)
			if data == nil {
				data = map[string]any{}
			}
			data[api.ToolFeedbackNextCalls] = steps.Calls
		}
	}
	return Decision{
		Effect: r.Effect,
		Code:   r.ID,
		Rule:   r.Qualified(),
		Data:   data,
		OnFire: append([]OnFireAction(nil), r.OnFire...),
		Copy:   RenderRuleCopy(r, facts),

		NextStepsErr: nextStepsErr,
	}, nil
}

// errorBlockDecision builds a fail_closed or substitute-rule block decision when
// rule evaluation or fact publication failed, without evaluating a partial activation.
func errorBlockDecision(r *Rule, gc *GuardContext, data map[string]any) Decision {
	if data == nil {
		data = rejectDataFor(gc, r.ID)
	}
	facts, err := ProjectActivation(gc)
	if err != nil {
		facts = data
	}
	return Decision{
		Effect: r.Effect,
		Code:   r.ID,
		Rule:   r.Qualified(),
		Data:   data,
		OnFire: append([]OnFireAction(nil), r.OnFire...),
		Copy:   RenderRuleCopy(r, facts),
	}
}
