package rules

import (
	"cmp"
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/registered"
)

// evaluateOrderedRules returns the first rule that denies the call. A rule that
// could not be evaluated might have denied it, so without another denial its
// error refuses the call.
func evaluateOrderedRules(registry *conditions.ConditionRegistry, rules []RuleEntry, eval EvalContext) (*RuleOutcome, error) {
	var unread error
	for _, rule := range rules {
		ok, err := MatchWhen(registry, rule.When, eval)
		if err != nil {
			if unread == nil {
				unread = err
			}
			continue
		}
		if !ok {
			continue
		}
		return rule.Deny(eval)
	}
	if unread != nil {
		return nil, unread
	}
	return &RuleOutcome{Allowed: true}, nil
}

// fileChangingWorkerTask reports a worker-round call whose named agent's
// tool profile grants a tool that changes files.
func fileChangingWorkerTask(tool string, args map[string]any) bool {
	return conditions.NamedAgentChangesFiles(tool, args)
}

// denyCode is the code identifier a deny rule names.
func denyCode(rule RuleEntry) string {
	return rule.Then.Deny.Code
}

// Deny returns the denial the rule declares, its text filled for the call.
func (rule RuleEntry) Deny(eval EvalContext) (*RuleOutcome, error) {
	deny := rule.Then.Deny
	ctx := eval.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	message, err := conditions.RenderPlanCopy(ctx, deny.Message, eval.BlueprintPath)
	if err != nil {
		return nil, fmt.Errorf("rule %s: %w", rule.ID, err)
	}
	required, err := conditions.RenderPlanCopy(ctx, deny.MinRequired, eval.BlueprintPath)
	if err != nil {
		return nil, fmt.Errorf("rule %s: %w", rule.ID, err)
	}
	// A rule names its code in YAML; posture loading refuses one with no row.
	code, _ := registered.Lookup(deny.Code)
	phase, label, err := deny.phase()
	if err != nil {
		return nil, fmt.Errorf("rule %s: %w", rule.ID, err)
	}
	out := refusal(code, message, phase)
	out.PhaseRequiredName = label
	out.MinRequired = cmp.Or(required, message)
	out.MaxPlaybook = deny.MaxPlaybook
	return out, nil
}

func refusal(code policycode.Code, message, phase string) *RuleOutcome {
	return &RuleOutcome{Code: code, Message: message, PhaseRequired: phase}
}
