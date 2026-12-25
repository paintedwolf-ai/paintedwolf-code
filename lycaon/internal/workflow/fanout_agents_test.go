package workflow

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/testutil"
	runstate "github.com/lycaon/lycaon/internal/workflow/runstate"
)

// For every catalog agent allowlisted for a read leg: the leg is refused
// exactly when the agent declares the coordinator role, and the allowlist
// shown on refusal leaves coordinator-role agents out.
func TestFanoutLegsFollowDeclaredCoordinatorRole(t *testing.T) {
	agents, err := agentdef.LoadEffective()
	testutil.FailErr(t, "agentdef.LoadEffective failed", err)
	var all, workers []string
	for _, agent := range agents {
		coordinator := slices.Contains(agent.TopologyRoles, agentdef.TopologyRoleCoordinator)
		all = append(all, agent.ID)
		if !coordinator {
			workers = append(workers, agent.ID)
		}
		plan := runstate.FanoutPlan{Legs: []runstate.FanoutPlanLeg{{AgentType: agent.ID, Prompt: "survey"}}}
		if refused := validateFanoutPlan(plan, []string{agent.ID}, nil, 1, false) != nil; refused != coordinator {
			t.Errorf("%s: leg refused = %v, declares coordinator role %v", agent.ID, refused, coordinator)
		}
	}
	if got, want := formatWorkerAgentAllowlist(all), formatWorkerAgentAllowlist(workers); got != want {
		t.Errorf("allowlist over every agent = %q, over workers only = %q", got, want)
	}
}
