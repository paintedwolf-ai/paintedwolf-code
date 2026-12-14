package rules

import (
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/policycode/registered"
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

func truthy(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		return t != "" && t != "false"
	default:
		return v != nil
	}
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

func outcomeFromThen(rule RuleEntry) *RuleOutcome {
	deny := rule.Then.Deny
	code, _ := registered.Lookup(deny.Code)
	return &RuleOutcome{
		Code:              code,
		RejectCode:        code,
		Message:           deny.Message,
		PhaseRequired:     deny.PhaseRequired,
		PhaseRequiredName: deny.PhaseRequiredName,
		MinRequired:       deny.MinRequired,
		MaxPlaybook:       deny.MaxPlaybook,
	}
}
