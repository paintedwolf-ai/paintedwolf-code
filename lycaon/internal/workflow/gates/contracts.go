package gates

import (
	"context"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
	"strings"
)

// GateLeaf is one gate's own result. Err means it could not be evaluated.
type GateLeaf struct {
	Name string
	Met  bool
	Err  error
	// Dormant marks a gate whose work has not started, so it asks for nothing
	// yet. Only GateLeaves reports it.
	Dormant bool
}

// GateCheckResult captures gate evaluation outcome for Advance and auto-advance.
type GateCheckResult struct {
	Reason       string
	FailedGate   string
	FailedLeaves []string
	// Leaves holds each gate's own result, including when the check as a whole
	// returned an error.
	Leaves []GateLeaf
}

// GateEvaluator checks whether the current phase gate is satisfied before advance.
type GateEvaluator interface {
	PhaseGateMet(ctx context.Context, manifest workflowdef.Manifest, run *api.WorkflowRun, vars map[string]any) (bool, GateCheckResult, error)
	// GateLeaves evaluates each named gate of def on its own, in order.
	GateLeaves(ctx context.Context, def workflowdef.PhaseDef, run *api.WorkflowRun, vars map[string]any, names []string) []GateLeaf
}

func SatisfiedInVars(vars map[string]any, gate string) bool {
	gate = strings.TrimSpace(gate)
	if gate == "" {
		return true
	}
	if vars == nil {
		return false
	}
	gates, _ := vars["gates"].(map[string]any)
	if gates == nil {
		return false
	}
	ok, _ := gates[gate].(bool)
	return ok
}
