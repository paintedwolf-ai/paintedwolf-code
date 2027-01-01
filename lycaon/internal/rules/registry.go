package rules

import (
	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/conditions"
)

// RegisterRuleConditions registers rule-engine condition primitives.
func RegisterRuleConditions(reg *conditions.ConditionRegistry) error {
	if reg == nil {
		return nil
	}
	type entry struct {
		name string
		fn   func(EvalContext) (bool, error)
	}
	entries := []entry{
		// A record acts under the name of the tool whose rules hold for it, so these
		// two still decide in rules that a project wrote for the tools.
		{"tool_is_workflow_advance", func(e EvalContext) (bool, error) {
			return e.ToolName == "workflow_advance", nil
		}},
		{"tool_is_workflow_transition", func(e EvalContext) (bool, error) {
			return e.ToolName == "workflow_transition", nil
		}},
		{"research_task", func(e EvalContext) (bool, error) {
			return isResearchAgentTask(e.ToolArgs), nil
		}},
		{"critic_task", func(e EvalContext) (bool, error) {
			return isCriticAgentTask(e.ToolArgs), nil
		}},
		{"pack_runner_task", func(e EvalContext) (bool, error) {
			return fileChangingWorkerTask(e.ToolName, e.ToolArgs), nil
		}},
	}
	for _, ent := range entries {
		name := ent.name
		evalFn := ent.fn
		if err := reg.Register(name, func(wctx conditions.EvalContext) (bool, error) {
			return evalFn(EvalContext{EvalContext: wctx})
		}); err != nil {
			return err
		}
	}
	for _, pair := range []struct {
		name    string
		leaf    string
		negated bool
	}{
		{"stub_valid", "plan_stub_valid", false},
		{"stub_invalid", "plan_stub_valid", true},
		{"plan_not_approved", "human_approval", true},
		{"handoff_not_ready", "implement_workflow_ready", true},
	} {
		if err := reg.Register(pair.name, func(wctx conditions.EvalContext) (bool, error) {
			ok, err := reg.Evaluate(pair.leaf, wctx)
			return err == nil && ok != pair.negated, err
		}); err != nil {
			return err
		}
	}
	return nil
}

// The dispatch class comes from the capabilities the agent declares, so a new
// agent is classified by its own YAML rather than by editing a list here.
func isResearchAgentTask(args map[string]any) bool {
	agent, _ := args["agent_type"].(string)
	return agentdef.DeclaresAny(agent, agentdef.DiscoveryCapabilities()...)
}

func isCriticAgentTask(args map[string]any) bool {
	agent, _ := args["agent_type"].(string)
	return agentdef.DeclaresAny(agent, agentdef.CritiqueCapabilities()...)
}
