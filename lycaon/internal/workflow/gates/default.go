package gates

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/vocabulary"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
)

// FailClosedGateEvaluator blocks unresolved domain gates.
type FailClosedGateEvaluator struct{}

func (FailClosedGateEvaluator) PhaseGateMet(_ context.Context, manifest workflowdef.Manifest, run *api.WorkflowRun, vars map[string]any) (bool, GateCheckResult, error) {
	if run == nil {
		return true, GateCheckResult{}, nil
	}
	def, ok := manifest.PhaseForRun(run, run.CurrentPhase)
	if !ok {
		return true, GateCheckResult{}, nil
	}
	cw := strings.TrimSpace(def.CompleteWhen)
	switch cw {
	case vocabulary.CompleteWhenGatesSatisfied:
		var failed []string
		leaves := make([]GateLeaf, 0, len(def.Gates))
		for _, gate := range def.Gates {
			met := SatisfiedInVars(vars, gate)
			leaves = append(leaves, GateLeaf{Name: gate, Met: met})
			if !met {
				failed = append(failed, gate)
			}
		}
		if len(failed) > 0 {
			return false, GateCheckResult{
				Reason:       vocabulary.CompleteWhenGatesSatisfied,
				FailedGate:   failed[0],
				FailedLeaves: failed,
				Leaves:       leaves,
			}, nil
		}
		return true, GateCheckResult{Leaves: leaves}, nil
	case "":
		return true, GateCheckResult{}, nil
	default:
		if strings.HasPrefix(cw, vocabulary.CompleteWhenGateSatisfied) {
			gate := strings.TrimPrefix(cw, vocabulary.CompleteWhenGateSatisfied)
			if SatisfiedInVars(vars, gate) {
				return true, GateCheckResult{Reason: cw, Leaves: []GateLeaf{{Name: gate, Met: true}}}, nil
			}
			return false, GateCheckResult{
				Reason:       cw,
				FailedGate:   gate,
				FailedLeaves: []string{gate},
				Leaves:       []GateLeaf{{Name: gate}},
			}, nil
		}
		if workflowdef.IsKnownCompleteWhen(cw) {
			return false, GateCheckResult{
				Reason:       cw,
				FailedGate:   cw,
				FailedLeaves: []string{cw},
				Leaves:       []GateLeaf{{Name: cw}},
			}, nil
		}
		return false, GateCheckResult{
			Reason:       "unknown complete_when: " + cw,
			FailedGate:   cw,
			FailedLeaves: []string{cw},
			Leaves:       []GateLeaf{{Name: cw}},
		}, nil
	}
}

// GateLeaves reads each gate from the run's recorded gates.
func (FailClosedGateEvaluator) GateLeaves(_ context.Context, _ workflowdef.PhaseDef, _ *api.WorkflowRun, vars map[string]any, names []string) []GateLeaf {
	leaves := make([]GateLeaf, 0, len(names))
	for _, name := range names {
		leaves = append(leaves, GateLeaf{Name: name, Met: SatisfiedInVars(vars, name)})
	}
	return leaves
}
