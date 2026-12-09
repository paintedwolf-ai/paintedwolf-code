package oar

import (
	"context"
	"maps"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/registered"
	"github.com/lycaon/lycaon/pkg/api"
)

func decisionFromRule(ctx context.Context, r *Rule, gc *GuardContext, data map[string]any) Decision {
	if data == nil {
		data = rejectDataFor(gc, r.ID)
	}
	facts := activation(gc)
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
		Code:   ruleCode(r.ID),
		Rule:   r.Qualified(),
		Data:   data,
		OnFire: append([]OnFireAction(nil), r.OnFire...),
		Copy:   RenderRuleCopy(r, facts),

		NextStepsErr: nextStepsErr,
	}
}

// ruleCode is the declared code a rule row raises under its identifier; an
// installed pack's rule declares its row in the effective registry.
func ruleCode(id string) policycode.Code {
	code, _ := registered.Lookup(id)
	return code
}
