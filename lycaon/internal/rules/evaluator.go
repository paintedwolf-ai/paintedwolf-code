package rules

import (
	"github.com/lycaon/lycaon/internal/conditions"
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
		return outcomeFromThen(rule), nil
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

func outcomeFromThen(rule RuleEntry) *RuleOutcome {
	deny := rule.Then.Deny
	// A rule names its code in YAML; posture loading refuses one with no row.
	code, _ := registered.Lookup(deny.Code)
	return &RuleOutcome{
		Allowed:           false,
		Code:              code,
		RejectCode:        code,
		Message:           deny.Message,
		PhaseRequired:     deny.PhaseRequired,
		PhaseRequiredName: deny.PhaseRequiredName,
		MinRequired:       deny.MinRequired,
		MaxPlaybook:       deny.MaxPlaybook,
	}
}
