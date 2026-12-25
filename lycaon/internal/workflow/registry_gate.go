package workflow

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/boolexpr"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/vocabulary"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowgates "github.com/lycaon/lycaon/internal/workflow/gates"
	"github.com/lycaon/lycaon/pkg/api"
)

var workflowGateLog = observability.LazyComponent("workflow_gate")

// RegistryGateEvaluator evaluates manifest complete_when via conditions.ConditionRegistry.
type RegistryGateEvaluator struct {
	Registry *conditions.ConditionRegistry
	Sessions SessionLookup
}

// SessionLookup loads session context for gate evaluation.
type SessionLookup interface {
	Get(ctx context.Context, sessionID string) (*api.Session, error)
}

func (e RegistryGateEvaluator) PhaseGateMet(ctx context.Context, manifest workflowdef.Manifest, run *api.WorkflowRun, vars map[string]any) (bool, workflowgates.GateCheckResult, error) {
	if run == nil {
		return true, workflowgates.GateCheckResult{}, nil
	}
	def, ok := manifest.PhaseForRun(run, run.CurrentPhase)
	if !ok {
		return true, workflowgates.GateCheckResult{}, nil
	}
	if gate := uncommittedReviewGate(def, vars); gate != "" {
		return false, workflowgates.GateCheckResult{Reason: vocabulary.CompleteWhenGatesSatisfied, FailedGate: gate, FailedLeaves: []string{gate}, Leaves: []workflowgates.GateLeaf{{Name: gate}}}, nil
	}
	return e.evaluatePrimaryGate(ctx, def, run, vars)
}

// uncommittedReviewGate is the review phase's evidence gate until the host has
// recorded it. Review evidence may be prepared before its command commits, and
// only the committed gate can authorize leaving the phase.
func uncommittedReviewGate(def workflowdef.PhaseDef, vars map[string]any) string {
	if def.ReviewLoop == nil {
		return ""
	}
	if gate := "evidence_passed:" + def.ReviewLoop.EvidenceKey; !workflowgates.SatisfiedInVars(vars, gate) {
		return gate
	}
	return ""
}

// GateLeaves evaluates each named gate of def on its own, in order.
func (e RegistryGateEvaluator) GateLeaves(ctx context.Context, def workflowdef.PhaseDef, run *api.WorkflowRun, vars map[string]any, names []string) []workflowgates.GateLeaf {
	if e.Registry == nil {
		return unmetLeaves(names)
	}
	ec, err := e.buildEvalContext(ctx, def, run, vars)
	if err != nil {
		leaves := unmetLeaves(names)
		for i := range leaves {
			leaves[i].Err = err
		}
		return leaves
	}
	ec.Phase = def.ID
	uncommitted := uncommittedReviewGate(def, vars)
	leaves := evaluateLeaves(e.Registry, ec, names)
	for i := range leaves {
		if leaves[i].Name == uncommitted {
			leaves[i].Met, leaves[i].Err = false, nil
		}
		applicable, err := e.Registry.Applicable(leaves[i].Name, ec)
		leaves[i].Dormant = err == nil && !applicable
	}
	return leaves
}

func (e RegistryGateEvaluator) evaluatePrimaryGate(ctx context.Context, def workflowdef.PhaseDef, run *api.WorkflowRun, vars map[string]any) (bool, workflowgates.GateCheckResult, error) {
	cw := strings.TrimSpace(def.CompleteWhen)
	switch cw {
	case vocabulary.CompleteWhenGatesSatisfied:
		return e.evaluateGateList(ctx, def, run, vars, def.Gates, vocabulary.CompleteWhenGatesSatisfied)
	case "":
		return true, workflowgates.GateCheckResult{}, nil
	default:
		if strings.HasPrefix(cw, vocabulary.CompleteWhenGateSatisfied) {
			gate := strings.TrimPrefix(cw, vocabulary.CompleteWhenGateSatisfied)
			return e.evaluateGateList(ctx, def, run, vars, []string{gate}, cw)
		}
		return e.ExpressionMet(ctx, cw, def, run, vars)
	}
}

func (e RegistryGateEvaluator) evaluateGateList(ctx context.Context, def workflowdef.PhaseDef, run *api.WorkflowRun, vars map[string]any, gates []string, reason string) (bool, workflowgates.GateCheckResult, error) {
	reg := e.Registry
	if reg == nil {
		return false, workflowgates.GateCheckResult{Reason: reason, FailedGate: reason, FailedLeaves: gates, Leaves: unmetLeaves(gates)}, nil
	}
	ec, err := e.buildEvalContext(ctx, def, run, vars)
	if err != nil {
		return false, workflowgates.GateCheckResult{}, err
	}
	leaves := evaluateLeaves(reg, ec, gates)
	failed, err := failedLeaves(leaves)
	if err != nil {
		return false, workflowgates.GateCheckResult{Leaves: leaves}, err
	}
	if len(failed) > 0 {
		workflowGateLog.Debug("phase gates not satisfied",
			"session_id", ec.SessionID,
			"workflow_id", ec.WorkflowID,
			"phase", ec.Phase,
			"blueprint_path", ec.BlueprintPath,
			"failed_leaves", failed,
		)
		return false, workflowgates.GateCheckResult{
			Reason:       reason,
			FailedGate:   failed[0],
			FailedLeaves: failed,
			Leaves:       leaves,
		}, nil
	}
	return true, workflowgates.GateCheckResult{Leaves: leaves}, nil
}

func (e RegistryGateEvaluator) ExpressionMet(ctx context.Context, expr string, def workflowdef.PhaseDef, run *api.WorkflowRun, vars map[string]any) (bool, workflowgates.GateCheckResult, error) {
	reg := e.Registry
	if reg == nil {
		return false, workflowgates.GateCheckResult{Reason: expr, FailedGate: expr, FailedLeaves: []string{expr}, Leaves: unmetLeaves([]string{expr})}, nil
	}
	ec, err := e.buildEvalContext(ctx, def, run, vars)
	if err != nil {
		return false, workflowgates.GateCheckResult{}, err
	}

	// A bare gate leaf parses to a one-node tree, so there is no second path.
	node, err := reg.ParseExpression(expr)
	if err != nil {
		return false, workflowgates.GateCheckResult{Reason: "invalid complete_when: " + expr, FailedGate: expr, FailedLeaves: []string{expr}, Leaves: unmetLeaves([]string{expr})}, nil //nolint:nilerr // parse failure becomes a structured gate-deny reason rather than a fatal error
	}
	matched, err := reg.EvaluateExpression(node, ec)
	if err != nil {
		return false, workflowgates.GateCheckResult{Leaves: []workflowgates.GateLeaf{{Name: expr, Err: err}}}, err
	}
	if matched {
		return true, workflowgates.GateCheckResult{Leaves: metExpressionLeaves(reg, ec, node, expr)}, nil
	}
	leaves := evaluateLeaves(reg, ec, boolexpr.CollectIdents(node))
	failed, err := failedLeaves(leaves)
	if err != nil {
		return false, workflowgates.GateCheckResult{Leaves: leaves}, err
	}
	if len(failed) == 0 {
		failed = []string{expr}
		leaves = append(leaves, workflowgates.GateLeaf{Name: expr})
	}
	return false, workflowgates.GateCheckResult{
		Reason:       expr,
		FailedGate:   failed[0],
		FailedLeaves: failed,
		Leaves:       leaves,
	}, nil
}

// metExpressionLeaves lists the leaves that hold in a met expression. A leaf
// the expression did not need is left out: it is not a requirement.
func metExpressionLeaves(reg *conditions.ConditionRegistry, ec conditions.EvalContext, node boolexpr.Node, expr string) []workflowgates.GateLeaf {
	if ident, ok := node.(boolexpr.Ident); ok {
		return []workflowgates.GateLeaf{{Name: ident.Name, Met: true}}
	}
	var held []workflowgates.GateLeaf
	for _, leaf := range evaluateLeaves(reg, ec, boolexpr.CollectIdents(node)) {
		if leaf.Met {
			held = append(held, leaf)
		}
	}
	if len(held) == 0 {
		return []workflowgates.GateLeaf{{Name: expr, Met: true}}
	}
	return held
}

func (e RegistryGateEvaluator) buildEvalContext(ctx context.Context, def workflowdef.PhaseDef, run *api.WorkflowRun, vars map[string]any) (conditions.EvalContext, error) {
	var sess *api.Session
	if e.Sessions != nil && run != nil && run.SessionID != "" {
		var err error
		if sess, err = e.Sessions.Get(ctx, run.SessionID); err != nil {
			return conditions.EvalContext{}, fmt.Errorf("read session for workflow gates: %w", err)
		}
	}
	ec := conditions.EvalContextFromRun(ctx, sess, run, vars)
	ec.PhaseDeclaresHumanApproval = def.HumanApproval != nil
	ec.BindTopologyStage = def.BindTopologyStage
	ec.BindParallelGroup = append([]string(nil), def.BindParallelGroup...)
	return ec, nil
}

func unmetLeaves(names []string) []workflowgates.GateLeaf {
	out := make([]workflowgates.GateLeaf, 0, len(names))
	for _, name := range names {
		out = append(out, workflowgates.GateLeaf{Name: name})
	}
	return out
}

func evaluateLeaves(reg *conditions.ConditionRegistry, ec conditions.EvalContext, names []string) []workflowgates.GateLeaf {
	var out []workflowgates.GateLeaf
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		met, err := reg.Evaluate(name, ec)
		if conditions.IsUnknownCondition(err) {
			// An unregistered gate fails closed.
			met, err = false, nil
		}
		out = append(out, workflowgates.GateLeaf{Name: name, Met: met && err == nil, Err: err})
	}
	return out
}

// failedLeaves names the unmet leaves, or returns the first leaf's error.
func failedLeaves(leaves []workflowgates.GateLeaf) ([]string, error) {
	var failed []string
	for _, leaf := range leaves {
		if leaf.Err != nil {
			return nil, leaf.Err
		}
		if !leaf.Met {
			failed = append(failed, leaf.Name)
		}
	}
	return failed, nil
}
