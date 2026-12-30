package runtime

import (
	"context"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/pkg/api"
)

type Sessions interface {
	Get(context.Context, string) (*api.Session, error)
}
type ApprovalState interface {
	AwaitsHumanApproval(context.Context, *api.WorkflowRun, map[string]any) (bool, error)
	InheritedApprovalSnapshot(context.Context, *api.WorkflowRun) *inject.BlueprintApprovalView
}
type CoverageFacts interface {
	CoverageFacts(context.Context, *api.WorkflowRun, workflowdef.Manifest) (reviewcoverage.Facts, error)
}

// PhaseChecks is the evaluation of a run's phases that advancing also enforces.
type PhaseChecks interface {
	PhaseGates(context.Context, *api.WorkflowRun, workflowdef.PhaseDef, map[string]any) []workflowphases.PhaseGate
	ObligationChecks(context.Context, *api.WorkflowRun) ([]workflowphases.TransitionCheck, error)
}
type ObligationHolds interface {
	HostObligationHeldForRun(context.Context, *api.WorkflowRun) (bool, error)
}
