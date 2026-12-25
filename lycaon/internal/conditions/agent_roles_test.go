package conditions_test

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/testutil"
)

// agent_is_plan_writer follows the named agent's declared plan capability for
// every catalog agent; an unknown or empty agent is role-neutral.
func TestAgentIsPlanWriterFollowsDeclaredCapability(t *testing.T) {
	reg := conditions.NewRegistry()
	if err := conditions.RegisterCoreConditions(reg, conditions.CoreDeps{}); err != nil {
		testutil.FailErr(t, "conditions.RegisterCoreConditions failed", err)
	}
	profiles, err := agentdef.LoadEffective()
	testutil.FailErr(t, "agentdef.LoadEffective failed", err)
	cases := map[string]bool{"": false, "agent-the-catalog-does-not-know": false}
	for _, p := range profiles {
		cases[p.ID] = slices.Contains(p.Capabilities, agentdef.CapabilityPlan)
	}
	for agent, want := range cases {
		got, err := reg.Evaluate("agent_is_plan_writer", conditions.EvalContext{
			ToolName: "task",
			ToolArgs: map[string]any{"agent_type": agent},
		})
		if err != nil {
			t.Fatalf("%q: %v", agent, err)
		}
		if got != want {
			t.Fatalf("agent_is_plan_writer(%q) = %v, want declared plan capability %v", agent, got, want)
		}
	}
}
