package oar

import (
	"context"
	"maps"

	"github.com/lycaon/lycaon/pkg/api"
)

func decisionFromRule(ctx context.Context, holder *evalHolder, r *Rule, gc *GuardContext, data map[string]any) (Decision, error) {
	if data == nil {
		data = rejectDataFor(gc, r.ID)
	}
	facts, err := holder.activationFor(gc)
	if err != nil {
		return Decision{}, err
	}
	var nextStepsErr error
	if bindsNextSteps(r) {
		// The rule's copy reads the facts as they were before its steps' own.
		facts = maps.Clone(facts)
		steps := resolveNextSteps(ctx, holder, r, gc)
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
	decision := Decision{
		Effect:       r.Effect,
		Code:         r.Code,
		Rule:         r.Qualified(),
		Data:         data,
		OnFire:       append([]OnFireAction(nil), r.OnFire...),
		Copy:         RenderRuleCopy(r, facts),
		NextStepsErr: nextStepsErr,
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
		Effect: r.Effect,
		Code:   r.Code,
		Rule:   r.Qualified(),
		Data:   data,
		OnFire: append([]OnFireAction(nil), r.OnFire...),
		Copy:   renderedCopy,
	}
	decision.Code = decision.RaisedCode()
	return decision
}
