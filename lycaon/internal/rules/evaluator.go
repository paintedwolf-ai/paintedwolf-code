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
	deny, _ := rule.Then["deny"].(map[string]any)
	id, _ := deny["code"].(string)
	return id
}

func outcomeFromThen(rule RuleEntry) *RuleOutcome {
	then := rule.Then
	if then == nil {
		return &RuleOutcome{Allowed: true}
	}
	if deny, ok := then["deny"].(map[string]any); ok {
		// A rule names its code in YAML; posture loading refuses one with no row.
		code, _ := registered.Lookup(denyCode(rule))
		msg, _ := deny["message"].(string)
		out := &RuleOutcome{
			Allowed:    false,
			Code:       code,
			Message:    msg,
			RejectCode: code,
		}
		if v, _ := deny["phase_required"].(string); v != "" {
			out.PhaseRequired = v
		}
		if v, _ := deny["phase_required_name"].(string); v != "" {
			out.PhaseRequiredName = v
		}
		if v, _ := deny["min_required"].(string); v != "" {
			out.MinRequired = v
		}
		if v, _ := deny["max_playbook"].(string); v != "" {
			out.MaxPlaybook = v
		}
		return out
	}
	return &RuleOutcome{Allowed: true}
}
