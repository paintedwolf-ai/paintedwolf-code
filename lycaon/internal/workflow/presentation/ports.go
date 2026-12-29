package presentation

import (
	"context"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowgates "github.com/lycaon/lycaon/internal/workflow/gates"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/pkg/api"
)

type AskProjection interface {
	ReconcileCoordinatorAskProjection(context.Context, string, map[string]any)
}

type TopologyLegSource interface {
	RunTopologyLegs(context.Context, *api.WorkflowRun, string, map[string]string) ([]api.WorkflowTopologyLeg, error)
}
type HumanApprovals interface {
	CurrentApproval(context.Context, *api.WorkflowRun, map[string]any) (workflowgates.HumanApproval, error)
}
type ObligationStatus interface {
	Status(context.Context, *api.WorkflowRun, workflowdef.PhaseDef) []api.WorkflowRunObligation
}
type ChoiceTransitions interface {
	EvaluateTransition(context.Context, *api.WorkflowRun, workflowphases.TransitionRequest) workflowphases.TransitionEvaluation
}

type StartProposal interface {
	ProposedStart(context.Context, string) (string, string, string, bool, error)
}
