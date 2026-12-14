package rules

import (
	"strings"

	"github.com/lycaon/lycaon/internal/conditions"
)

func evaluateOrderedRules(registry *conditions.ConditionRegistry, rules []RuleEntry, eval EvalContext) (*RuleOutcome, error) {
	for _, rule := range rules {
		ok, err := MatchWhen(registry, rule.When, eval)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		return outcomeFromThen(rule), nil
	}
	return &RuleOutcome{Allowed: true}, nil
}

func isImplementerTask(args map[string]any) bool {
	agent, _ := args["agent_type"].(string)
	return strings.EqualFold(agent, "implementer")
}

func outcomeFromThen(rule RuleEntry) *RuleOutcome {
	deny := rule.Then.Deny
	return &RuleOutcome{
		Code:              deny.Code,
		RejectCode:        deny.Code,
		Message:           deny.Message,
		PhaseRequired:     deny.PhaseRequired,
		PhaseRequiredName: deny.PhaseRequiredName,
		MinRequired:       deny.MinRequired,
		MaxPlaybook:       deny.MaxPlaybook,
	}
}
