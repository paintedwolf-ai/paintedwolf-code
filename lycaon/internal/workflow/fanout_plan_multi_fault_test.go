package workflow

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPlanValidationCollectsAllFaultsAtOnce(t *testing.T) {
	t.Parallel()

	plan := runstate.FanoutPlan{
		Legs: []runstate.FanoutPlanLeg{
			{
				AgentType: "implementer",
				Subject:   "Auth",
				Prompt:    "Check auth",
				Scope:     &api.TaskScope{Mode: api.TaskScopeModeWrite},
			},
		},
	}
	var faults []PlanFault
	faults = append(faults, PlanFault{Leg: 2, Field: "rationale", Reason: "differs"})
	for i, leg := range plan.Legs {
		var legFaults []PlanFault
		plan.Legs[i], legFaults = completeLegFaults(i, leg)
		faults = append(faults, legFaults...)
	}
	limits := legLimits{
		allowed:     []string{"security-reviewer", "skeptic"},
		reviewers:   []string{"skeptic"},
		max:         5,
		threatModel: true,
		doneWhen:    true,
	}
	faults = append(faults, limits.checkAll(plan)...)

	err := planRefusal(faults)
	rej := toolrejection.AsToolReject(err)
	if rej == nil {
		t.Fatalf("expected ToolReject, got %v", err)
	}
	raw, ok := rej.Data["plan_faults"].([]string)
	if !ok || len(raw) < 4 {
		t.Fatalf("expected >=4 faults in plan_faults, got %#v", rej.Data["plan_faults"])
	}
	joined := strings.Join(raw, "\n")
	for _, want := range []string{"rationale", "scope", "threat_model", "agent_type", "done_when"} {
		if !strings.Contains(joined, want) {
			t.Errorf("plan_faults missing %q:\n%s", want, joined)
		}
	}
	allowed, _ := rej.Data["workflow_allowed_agents"].([]string)
	if !slices.Contains(allowed, "security-reviewer") {
		t.Errorf("workflow_allowed_agents = %v, want security-reviewer", allowed)
	}
}
