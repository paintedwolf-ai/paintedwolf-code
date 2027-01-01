package runstate

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
)

type FanoutPlanLeg struct {
	ID string `json:"id"`
	// RowID is the record that stated the leg, absent in plans of earlier versions.
	RowID     string `json:"row_id,omitempty"`
	AgentType string `json:"agent_type"`
	// Subject names the area the leg covers for a reader who never saw the
	// plan, such as "Desktop app".
	Subject  string         `json:"subject"`
	Prompt   string         `json:"prompt"`
	DoneWhen []string       `json:"done_when,omitempty"`
	Scope    *api.TaskScope `json:"scope,omitempty"`
}

type FanoutPlan struct {
	Phase       string          `json:"phase"`
	MaxAttempts int             `json:"max_attempts"`
	Legs        []FanoutPlanLeg `json:"legs"`
	Rationale   string          `json:"rationale,omitempty"`
	ThreatModel string          `json:"threat_model,omitempty"`
}

func StampFanoutPlan(vars map[string]any, plan FanoutPlan) map[string]any {
	vars = CloneVars(vars)
	raw, err := json.Marshal(plan)
	if err != nil {
		return vars
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return vars
	}
	delete(vars, "fanout_coverage")
	delete(vars, "fanout_settled")
	plans, _ := vars["fanout_plans"].(map[string]any)
	plans = CloneVars(plans)
	plans[plan.Phase] = decoded
	vars["fanout_plans"] = plans
	return vars
}

func decodeFanoutPlan(raw any) (FanoutPlan, bool) {
	b, err := json.Marshal(raw)
	if err != nil {
		return FanoutPlan{}, false
	}
	var plan FanoutPlan
	if err := json.Unmarshal(b, &plan); err != nil {
		return FanoutPlan{}, false
	}
	if len(plan.Legs) == 0 {
		return FanoutPlan{}, false
	}
	return plan, true
}

func FanoutPlanForPhase(vars map[string]any, phase workflowdef.PhaseDef) (FanoutPlan, bool) {
	if !workflowdef.PhaseHasGate(phase, "worker_cycle_ready") {
		return FanoutPlan{}, false
	}
	return FanoutPlanForExecution(vars, phase.ID)
}

func FanoutPlanForExecution(vars map[string]any, phase string) (FanoutPlan, bool) {
	plans, _ := vars["fanout_plans"].(map[string]any)
	raw, ok := plans[phase]
	if !ok {
		return FanoutPlan{}, false
	}
	return decodeFanoutPlan(raw)
}

// FanoutPlans returns the run's plans in the order of their phases' names.
func FanoutPlans(vars map[string]any) []FanoutPlan {
	plans, _ := vars["fanout_plans"].(map[string]any)
	var out []FanoutPlan
	for _, phase := range slices.Sorted(maps.Keys(plans)) {
		if plan, ok := decodeFanoutPlan(plans[phase]); ok {
			plan.Phase = phase
			out = append(out, plan)
		}
	}
	return out
}

func FormatFanoutPlan(plan FanoutPlan) string {
	var b strings.Builder
	if tm := strings.TrimSpace(plan.ThreatModel); tm != "" {
		b.WriteString("Threat model: ")
		b.WriteString(tm)
		b.WriteString("\n\n")
	}
	for i, leg := range plan.Legs {
		if i > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "%d. %s: **%s** [workflow_work_id=%s] — %s", i+1, leg.Subject, leg.AgentType, leg.ID, leg.Prompt)
		if leg.Scope != nil && len(leg.Scope.Paths) > 0 {
			fmt.Fprintf(&b, " (focus: %s)", strings.Join(leg.Scope.Paths, ", "))
		}
	}
	if r := strings.TrimSpace(plan.Rationale); r != "" {
		b.WriteString("\n\nRationale: ")
		b.WriteString(r)
	}
	fmt.Fprintf(&b, "\n\nAttempt allowance per leg: %d", max(1, plan.MaxAttempts))
	return strings.TrimSpace(b.String())
}
