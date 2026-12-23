package toolpolicy

import (
	"context"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/jsonvalue"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// policyFacts lives for one listing or invocation, never across requests.
type policyFacts struct {
	workflow         WorkflowSnapshot
	postureRules     []string
	projectRootCount int
	overlayRootPaths []string
	planProgress     guidance.PlanProgress
}

// BuildEvalContext assembles fresh rule facts for one tool invocation.
func BuildEvalContext(ctx context.Context, deps EngineDeps, sess *api.Session, toolName string, args map[string]any) (rules.EvalContext, error) {
	facts, err := capturePolicyFacts(ctx, deps, sess)
	if err != nil {
		return rules.EvalContext{}, err
	}
	return facts.forTool(sess, toolName, args), nil
}

func capturePolicyFacts(ctx context.Context, deps EngineDeps, sess *api.Session) (policyFacts, error) {
	var facts policyFacts
	if frame, ok := coordinatorTurnFrameFromContext(ctx); ok {
		facts = policyFactsFromFrame(frame)
	} else {
		if deps.Workflows != nil && sess != nil {
			state, err := deps.Workflows(ctx, sess.ID)
			if err != nil {
				return facts, err
			}
			facts.workflow = state
		}
		facts.postureRules = postureRulesForSession(ctx, deps, sess)
		if deps.ProjectRootCount != nil && sess != nil {
			facts.projectRootCount = deps.ProjectRootCount(ctx, sess)
		}
		if deps.OverlayRootPaths != nil && sess != nil {
			facts.overlayRootPaths = deps.OverlayRootPaths(ctx, sess)
		}
	}
	if agents, ok := TaskSpawnAllowlistFromContext(ctx); ok {
		facts.workflow.AllowedAgents = agents
	}
	facts.workflow.AllowedAgents = slices.Clone(facts.workflow.AllowedAgents)
	facts.workflow.ManifestRules = slices.Clone(facts.workflow.ManifestRules)
	facts.postureRules = slices.Clone(facts.postureRules)
	facts.overlayRootPaths = slices.Clone(facts.overlayRootPaths)
	facts.workflow.Vars = jsonvalue.CloneMap(facts.workflow.Vars)
	if err := facts.capturePlanProgress(ctx, sess); err != nil {
		return facts, err
	}
	return facts, nil
}

// capturePlanProgress projects the run manifest's plan milestones over the
// bound plan; a workflow that declares none has no plan progress.
func (f *policyFacts) capturePlanProgress(ctx context.Context, sess *api.Session) error {
	milestones := f.workflow.PlanMilestones
	if len(milestones) == 0 || strings.TrimSpace(f.workflow.PlanContent) == "" {
		return nil
	}
	vars := f.workflow.Vars
	progress, err := guidance.ComputePlanProgress(ctx, milestones, f.workflow.PlanContent, milestones.SkippedPhases(vars), guidance.DispatchFromVars(vars))
	if err != nil {
		return err
	}
	if sess != nil && strings.TrimSpace(f.workflow.BlueprintPath) != "" {
		progress.PlanPath = conditions.PlanPathForProject(sess.WorkspacePath, f.workflow.BlueprintPath)
	}
	f.planProgress = progress
	return nil
}

func policyFactsFromFrame(frame *inject.CoordinatorTurnFrame) policyFacts {
	state := WorkflowSnapshot{
		Phase: frame.RunContext.CurrentPhase, AllowedAgents: frame.RunContext.AllowedAgents,
		ManifestRules: frame.ManifestRules, PlanMilestones: frame.PlanMilestones, Vars: frame.ScaffoldVars,
		RunID: frame.RunContext.RunID, WorkflowID: frame.RunContext.WorkflowID,
		RunStatus:          api.WorkflowRunStatus(frame.RunContext.RunStatus),
		ReviewLoopActive:   frame.Runtime.PhaseExit != nil && frame.Runtime.PhaseExit.ReviewLoopKey != "",
		PhaseHumanApproval: frame.Runtime.PhaseHumanApproval,
	}
	if frame.Roster != nil {
		state.AllowedAgents = frame.Roster.Effective
	}
	if frame.Runtime.Blueprint != nil {
		state.BlueprintPath = frame.Runtime.Blueprint.Path
		state.PlanContent = frame.Runtime.BlueprintBody
	}
	return policyFacts{
		workflow: state, postureRules: frame.PostureRules,
		projectRootCount: frame.ProjectRootCount, overlayRootPaths: frame.OverlayRootPaths,
	}
}

func (f policyFacts) forTool(sess *api.Session, tool string, args map[string]any) rules.EvalContext {
	state := f.workflow
	eval := rules.NewEvalContext(sess, tool, args, state.Phase, state.BlueprintPath, state.PlanContent)
	eval.AllowedAgents = slices.Clone(state.AllowedAgents)
	eval.ManifestRules = slices.Clone(state.ManifestRules)
	eval.PostureRules = slices.Clone(f.postureRules)
	eval.ReviewLoopActive = state.ReviewLoopActive
	eval.PhaseDeclaresHumanApproval = state.PhaseHumanApproval
	eval.WorkflowRunID = state.RunID
	eval.WorkflowID = state.WorkflowID
	eval.RunStatus = state.RunStatus
	eval.Vars = jsonvalue.CloneMap(state.Vars)
	eval.ProjectRootCount = f.projectRootCount
	eval.OverlayRootPaths = slices.Clone(f.overlayRootPaths)
	eval.PlanProgress = f.planProgress
	eval.PlanProgress.SkippedPhases = slices.Clone(f.planProgress.SkippedPhases)
	return eval
}

func (f policyFacts) forNativeOperation(sess *api.Session, bound toolcontract.BoundOperation, args map[string]any) rules.EvalContext {
	op := bound
	eval := f.forTool(sess, op.Definition().ReadOnlyFacts().Identity, args)
	eval.NativeOperation = &op
	return eval
}

func (f policyFacts) forReachedEffect(sess *api.Session, effect toolcontract.ReachedEffect) rules.EvalContext {
	ef := effect
	var args map[string]any
	if ef.TargetPath != "" {
		args = map[string]any{"path": ef.TargetPath}
	}
	eval := f.forTool(sess, ef.InitiatingTool, args)
	eval.ReachedEffect = &ef
	return eval
}

func postureRulesForSession(ctx context.Context, deps EngineDeps, sess *api.Session) []string {
	if deps.Postures == nil || sess == nil || sess.Posture == "" {
		return nil
	}
	postures, err := deps.Postures(ctx, sess)
	if err != nil || postures == nil {
		return nil
	}
	paths, err := postures.RulesPaths(sess.Posture)
	if err != nil {
		return nil
	}
	return append([]string(nil), paths...)
}
