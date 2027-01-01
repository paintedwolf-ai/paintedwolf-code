package rules

import (
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/policycode"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestDisallowedAgentRule(t *testing.T) {
	reg := ruleTestRegistry(t)
	rules := []RuleEntry{{
		ID: "deny_bad_agent",
		When: map[string]any{
			"tool_names_agent": true,
			"disallowed_agent": true,
		},
		Then: RuleAction{Deny: RuleDenial{Code: "DISALLOWED_AGENT", Message: "not allowed"}},
	}}
	outcome, err := evaluateOrderedRules(t.Context(), reg, rules, EvalContext{EvalContext: conditions.EvalContext{ToolName: "workers.insert", ToolArgs: map[string]any{"agent_type": "sentinel"}, AllowedAgents: []string{
		"plan-writer", "repo-researcher",
	}}})
	testutil.FailErr(t, "engine.Evaluate failed", err)
	if outcome.Allowed {
		t.Fatal("expected deny for disallowed agent")
	}
	if outcome.Code != policycode.DisallowedAgent {
		t.Fatalf("code = %q", outcome.Code)
	}

	outcome, err = evaluateOrderedRules(t.Context(), reg, rules, EvalContext{EvalContext: conditions.EvalContext{ToolName: "workers.insert", ToolArgs: map[string]any{"agent_type": "plan-writer"}, AllowedAgents: []string{
		"plan-writer", "repo-researcher",
	}}})
	testutil.FailErr(t, "engine.Evaluate failed", err)
	if !outcome.Allowed {
		t.Fatalf("expected allow for plan-writer, got %q", outcome.Code)
	}
}

// Changing a worker's agent with an instruction meets the same roster;
// instructing it without naming an agent changes nothing to check.
func TestDisallowedAgentCoversAgentChanges(t *testing.T) {
	reg := ruleTestRegistry(t)
	rules := []RuleEntry{{
		ID:   "deny_bad_agent",
		When: map[string]any{"tool_names_agent": true, "disallowed_agent": true},
		Then: RuleAction{Deny: RuleDenial{Code: "DISALLOWED_AGENT", Message: "not allowed"}},
	}}
	roster := []string{"repo-researcher"}
	outcome, err := evaluateOrderedRules(t.Context(), reg, rules, EvalContext{EvalContext: conditions.EvalContext{ToolName: "instructions.insert", ToolArgs: map[string]any{"worker_id": "scout", "agent_type": "implementer"}, AllowedAgents: roster}})
	testutil.FailErr(t, "evaluate agent change", err)
	if outcome.Allowed || outcome.Code != policycode.DisallowedAgent {
		t.Fatalf("agent change outside the roster = %+v", outcome)
	}
	outcome, err = evaluateOrderedRules(t.Context(), reg, rules, EvalContext{EvalContext: conditions.EvalContext{ToolName: "instructions.insert", ToolArgs: map[string]any{"worker_id": "scout"}, AllowedAgents: roster}})
	testutil.FailErr(t, "evaluate instruction", err)
	if !outcome.Allowed {
		t.Fatalf("instruction without an agent = %+v", outcome)
	}
}

func TestDisallowedAgentIgnoredWithoutAllowlist(t *testing.T) {
	reg := ruleTestRegistry(t)
	rules := []RuleEntry{{
		When: map[string]any{
			"tool_names_agent": true,
			"disallowed_agent": true,
		},
		Then: RuleAction{Deny: RuleDenial{Code: "DISALLOWED_AGENT", Message: "not allowed"}},
	}}
	outcome, err := evaluateOrderedRules(t.Context(), reg, rules, EvalContext{EvalContext: conditions.EvalContext{SessionPosture: api.SessionPostureOrchestrate, ToolName: "workers.insert", ToolArgs: map[string]any{"agent_type": "implementer"}}})
	testutil.FailErr(t, "engine.Evaluate failed", err)
	if !outcome.Allowed {
		t.Fatal("expected allow when workflow allowlist is empty")
	}
}

// A roster that filters out every declared agent leaves an empty, non-nil allowlist:
// any dispatch gets DISALLOWED_AGENT, never the unfiltered declared list.
func TestDisallowedAgentEmptyEffectiveRosterDeniesAll(t *testing.T) {
	reg := ruleTestRegistry(t)
	rules := []RuleEntry{{
		ID: "deny_bad_agent",
		When: map[string]any{
			"tool_names_agent": true,
			"disallowed_agent": true,
		},
		Then: RuleAction{Deny: RuleDenial{Code: "DISALLOWED_AGENT", Message: "not allowed"}},
	}}
	outcome, err := evaluateOrderedRules(t.Context(), reg, rules, EvalContext{EvalContext: conditions.EvalContext{
		ToolName: "workers.insert", ToolArgs: map[string]any{"agent_type": "implementer"},
		AllowedAgents: []string{},
	}})
	testutil.FailErr(t, "engine.Evaluate failed", err)
	if outcome.Allowed {
		t.Fatal("expected deny when the effective roster is attached and empty")
	}
	if outcome.Code != policycode.DisallowedAgent {
		t.Fatalf("code = %q", outcome.Code)
	}
}
