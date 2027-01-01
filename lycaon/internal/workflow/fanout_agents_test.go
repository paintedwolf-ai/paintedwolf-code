package workflow

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	runstate "github.com/lycaon/lycaon/internal/workflow/runstate"
)

func planFor(agent string) runstate.FanoutPlan {
	return runstate.FanoutPlan{Legs: []runstate.FanoutPlanLeg{{AgentType: agent, Prompt: "survey"}}}
}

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
		limits := legLimits{allowed: []string{agent.ID}, max: 1}
		if refused := limits.check(planFor(agent.ID)) != nil; refused != coordinator {
			t.Errorf("%s: leg refused = %v, declares coordinator role %v", agent.ID, refused, coordinator)
		}
	}
	reject := toolrejection.AsToolReject(legLimits{allowed: all, max: 1}.check(planFor("no-such-agent")))
	if reject == nil || !slices.Equal(reject.Data["workflow_allowed_agents"].([]string), workers) {
		t.Errorf("refusal = %+v, want the agents %v", reject, workers)
	}
}
