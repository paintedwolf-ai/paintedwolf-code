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
	// Review evidence may be prepared before its command commits. Only the
	// committed host gate can authorize leaving a review phase.
	if def.ReviewLoop != nil {
		gate := "evidence_passed:" + def.ReviewLoop.EvidenceKey
		gates, _ := vars["gates"].(map[string]any)
		committed, _ := gates[gate].(bool)
		if !committed {
			return false, workflowgates.GateCheckResult{Reason: vocabulary.CompleteWhenGatesSatisfied, FailedGate: gate, FailedLeaves: []string{gate}}, nil
		}
	}
	okPrimary, result, err := e.evaluatePrimaryGate(ctx, def, run, vars)
	if err != nil || !okPrimary {
		return okPrimary, result, err
	}
	return true, workflowgates.GateCheckResult{}, nil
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
		return false, workflowgates.GateCheckResult{Reason: reason, FailedGate: reason, FailedLeaves: gates}, nil
	}
	ec, err := e.buildEvalContext(ctx, def, run, vars)
	if err != nil {
		return false, workflowgates.GateCheckResult{}, err
	}
	failed, err := collectFailedLeaves(reg, ec, gates)
	if err != nil {
		return false, workflowgates.GateCheckResult{}, err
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
		}, nil
	}
	return true, workflowgates.GateCheckResult{}, nil
}

func (e RegistryGateEvaluator) ExpressionMet(ctx context.Context, expr string, def workflowdef.PhaseDef, run *api.WorkflowRun, vars map[string]any) (bool, workflowgates.GateCheckResult, error) {
	reg := e.Registry
	if reg == nil {
		return false, workflowgates.GateCheckResult{Reason: expr, FailedGate: expr, FailedLeaves: []string{expr}}, nil
	}
	ec, err := e.buildEvalContext(ctx, def, run, vars)
	if err != nil {
		return false, workflowgates.GateCheckResult{}, err
	}

	// A bare gate leaf parses to a one-node tree, so there is no second path.
	node, err := reg.ParseExpression(expr)
	if err != nil {
		return false, workflowgates.GateCheckResult{Reason: "invalid complete_when: " + expr, FailedGate: expr, FailedLeaves: []string{expr}}, nil //nolint:nilerr // parse failure becomes a structured gate-deny reason rather than a fatal error
	}
	matched, err := reg.EvaluateExpression(node, ec)
	if err != nil {
		return false, workflowgates.GateCheckResult{}, err
	}
	if matched {
		return true, workflowgates.GateCheckResult{}, nil
	}
	failed, err := collectFailedLeavesFromExpr(reg, ec, node)
	if err != nil {
		return false, workflowgates.GateCheckResult{}, err
	}
	if len(failed) == 0 {
		failed = []string{expr}
	}
	return false, workflowgates.GateCheckResult{
		Reason:       expr,
		FailedGate:   failed[0],
		FailedLeaves: failed,
	}, nil
}

func (e RegistryGateEvaluator) buildEvalContext(ctx context.Context, def workflowdef.PhaseDef, run *api.WorkflowRun, vars map[string]any) (conditions.EvalContext, error) {
	var sess *api.Session
	if e.Sessions != nil && run != nil && run.SessionID != "" {
		var err error
		sess, err = e.Sessions.Get(ctx, run.SessionID)
		if err != nil {
			return conditions.EvalContext{}, fmt.Errorf("read chat %s for its phase gates: %w", run.SessionID, err)
		}
	}
	ec := conditions.EvalContextFromRun(ctx, sess, run, vars)
	ec.PhaseDeclaresHumanApproval = def.HumanApproval != nil
	ec.BindTopologyStage = def.BindTopologyStage
	ec.BindParallelGroup = append([]string(nil), def.BindParallelGroup...)
	return ec, nil
}

func collectFailedLeaves(reg *conditions.ConditionRegistry, ec conditions.EvalContext, leaves []string) ([]string, error) {
	var failed []string
	for _, leaf := range leaves {
		leaf = strings.TrimSpace(leaf)
		if leaf == "" {
			continue
		}
		ok, err := reg.Evaluate(leaf, ec)
		if err != nil && !conditions.IsUnknownCondition(err) {
			return nil, err
		}
		if !ok {
			failed = append(failed, leaf)
		}
	}
	return failed, nil
}

func collectFailedLeavesFromExpr(reg *conditions.ConditionRegistry, ec conditions.EvalContext, node boolexpr.Node) ([]string, error) {
	return collectFailedLeaves(reg, ec, boolexpr.CollectIdents(node))
}
