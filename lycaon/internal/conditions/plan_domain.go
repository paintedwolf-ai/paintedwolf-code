package conditions

import (
	"errors"
	"io/fs"
	"strings"

	"github.com/lycaon/lycaon/internal/plantasks"
	"github.com/lycaon/lycaon/pkg/api"
)

func planAwaitingApproval(ctx EvalContext, deps RegistryDeps) (bool, error) {
	if !ctx.PhaseDeclaresHumanApproval || !DotPathTruthy(ctx.Vars, "human_approval.active") {
		return false, nil
	}
	approved, err := humanApprovalSatisfied(ctx, deps)
	return !approved && err == nil, err
}

// RegisterPlanDomain registers plan-workflow-only vocabulary evaluators.
func RegisterPlanDomain(reg *ConditionRegistry, deps RegistryDeps) error {
	if reg == nil {
		return nil
	}
	entries := []struct {
		name string
		fn   ConditionFunc
	}{
		{"plan_stub_valid", func(ctx EvalContext) (bool, error) {
			text, ok, err := planContent(ctx, deps)
			if err != nil || !ok {
				return false, err
			}
			return PlanStubValidText(text), nil
		}},
		{"plan_awaiting_approval", func(ctx EvalContext) (bool, error) {
			return planAwaitingApproval(ctx, deps)
		}},
		{"research_required", func(ctx EvalContext) (bool, error) {
			text, ok, err := planContent(ctx, deps)
			if err != nil || !ok {
				return false, err
			}
			return ResearchRequiredText(text), nil
		}},
		{"research_satisfied", func(ctx EvalContext) (bool, error) {
			return researchSatisfied(ctx, deps)
		}},
		{"review_loop_active", func(ctx EvalContext) (bool, error) {
			return ctx.ReviewLoopActive, nil
		}},
		{"scope_missing", func(ctx EvalContext) (bool, error) {
			return planSectionMissingEval(ctx, deps, "## Scope", "## Plan implementation scope")
		}},
		{"breaking_missing", func(ctx EvalContext) (bool, error) {
			return planSectionMissingEval(ctx, deps, "## Breaking changes", "## Breaking", "## Plan breaking changes")
		}},
		{"review_depth_missing", func(ctx EvalContext) (bool, error) {
			return planSectionMissingEval(ctx, deps, "## Plan review depth")
		}},
		{"implement_workflow_ready", func(ctx EvalContext) (bool, error) {
			return implementWorkflowReady(ctx, deps)
		}},
	}
	for _, e := range entries {
		if reg.Has(e.name) {
			continue
		}
		if err := reg.Register(e.name, e.fn); err != nil {
			return err
		}
	}
	return nil
}

func planSectionMissingEval(ctx EvalContext, deps RegistryDeps, headings ...string) (bool, error) {
	text, ok, err := planContent(ctx, deps)
	if err != nil || !ok {
		return err == nil, err
	}
	return PlanSectionMissing(text, headings...), nil
}

// planContent returns the run's plan text, false when it has none, or an error
// when a plan exists but could not be read.
func planContent(ctx EvalContext, deps RegistryDeps) (string, bool, error) {
	if strings.TrimSpace(ctx.PlanContent) != "" {
		return ctx.PlanContent, true, nil
	}
	path := strings.TrimSpace(ctx.BlueprintPath)
	if path != "" && deps.BlueprintContent != nil && strings.TrimSpace(ctx.ProjectDir) != "" {
		c, err := deps.BlueprintContent(ctx.Ctx, ctx.ProjectDir, path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, fs.ErrInvalid) {
			return "", false, err
		}
		if err == nil && strings.TrimSpace(c) != "" {
			return c, true, nil
		}
	}
	return "", false, nil
}

func validatePlanTasks(content string, stripTitle func(string) string) bool {
	legs, err := plantasks.ParseBlueprintLegsApproved(&api.Blueprint{Content: content}, stripTitle)
	if err != nil || len(legs) == 0 || legs[0].Default {
		return false
	}
	for _, leg := range legs {
		if strings.TrimSpace(leg.WorkID) == "" || !leg.HasTitle {
			return false
		}
	}
	return true
}

func planTechnicallyReady(ctx EvalContext, deps RegistryDeps) (bool, error) {
	if BoolVar(ctx.Vars, "decomposition_validated") {
		return true, nil
	}
	text, ok, err := planContent(ctx, deps)
	if err != nil || !ok {
		return false, err
	}
	if !PlanStubValidText(text) {
		return false, nil
	}
	return validatePlanTasks(text, deps.StripTitle), nil
}

func implementWorkflowReady(ctx EvalContext, deps RegistryDeps) (bool, error) {
	if !gateSatisfiedInVars(ctx.Vars, "human_approval") {
		return false, nil
	}
	return planTechnicallyReady(ctx, deps)
}

func researchSatisfied(ctx EvalContext, deps RegistryDeps) (bool, error) {
	if phaseSkipped(ctx.Vars, "research") {
		return true, nil
	}
	if BoolVar(ctx.Vars, "research_satisfied") {
		return true, nil
	}
	if gateSatisfiedInVars(ctx.Vars, "research_satisfied") {
		return true, nil
	}
	text, ok, err := planContent(ctx, deps)
	if err != nil {
		return false, err
	}
	// A missing blueprint declares no research requirement.
	if !ok || !ResearchRequiredText(text) {
		return true, nil
	}
	return false, nil
}
