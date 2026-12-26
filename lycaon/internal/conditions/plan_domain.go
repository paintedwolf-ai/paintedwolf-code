package conditions

import (
	"encoding/json"
	"fmt"
	"strings"
)

func planAwaitingApproval(ctx EvalContext, deps RegistryDeps) (bool, error) {
	_ = deps
	if !ctx.PhaseDeclaresHumanApproval || !DotPathTruthy(ctx.Vars, "human_approval.active") {
		return false, nil
	}
	if DotPathTruthy(ctx.Vars, "human_approval.issued") && DotPathTruthy(ctx.Vars, "human_approval.ready") {
		hash, _ := dotPathString(ctx.Vars, "human_approval.blueprint_hash")
		if strings.TrimSpace(hash) != "" {
			return false, nil
		}
	}
	return true, nil
}

const (
	planTasksMarkerStart = "<!-- lycaon:tasks"
	planTasksMarkerEnd   = "-->"
)

type planTask struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

func extractPlanTasks(content string) []planTask {
	start := strings.Index(content, planTasksMarkerStart)
	if start < 0 {
		return nil
	}
	rest := content[start+len(planTasksMarkerStart):]
	end := strings.Index(rest, planTasksMarkerEnd)
	if end < 0 {
		return nil
	}
	raw := strings.TrimSpace(rest[:end])
	var tasks []planTask
	if err := json.Unmarshal([]byte(raw), &tasks); err != nil {
		return nil
	}
	return tasks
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
			text, err := planContent(ctx, deps)
			return text != "" && PlanStubValidText(text), err
		}},
		{"plan_awaiting_approval", func(ctx EvalContext) (bool, error) {
			return planAwaitingApproval(ctx, deps)
		}},
		{"research_required", func(ctx EvalContext) (bool, error) {
			text, err := planContent(ctx, deps)
			return text != "" && ResearchRequiredText(text), err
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
	text, err := planContent(ctx, deps)
	if err != nil {
		return false, err
	}
	return text == "" || PlanSectionMissing(text, headings...), nil
}

// planContent reads the document that governs the run, empty when there is none.
func planContent(ctx EvalContext, deps RegistryDeps) (string, error) {
	content, path := ctx.PlanContent, strings.TrimSpace(ctx.BlueprintPath)
	if strings.TrimSpace(content) == "" && path != "" && deps.BlueprintContent != nil {
		var err error
		if content, err = deps.BlueprintContent(ctx.Ctx, ctx.ProjectDir, path); err != nil {
			return "", fmt.Errorf("read the plan: %w", err)
		}
	}
	if strings.TrimSpace(content) == "" {
		return "", nil
	}
	return content, nil
}

func validatePlanTasks(content string) bool {
	tasks := extractPlanTasks(content)
	if len(tasks) == 0 {
		return false
	}
	for _, task := range tasks {
		if strings.TrimSpace(task.ID) == "" || strings.TrimSpace(task.Title) == "" {
			return false
		}
	}
	return true
}

func planTechnicallyReady(ctx EvalContext, deps RegistryDeps) (bool, error) {
	if BoolVar(ctx.Vars, "decomposition_validated") {
		return true, nil
	}
	text, err := planContent(ctx, deps)
	return text != "" && PlanStubValidText(text) && validatePlanTasks(text), err
}

func implementWorkflowReady(ctx EvalContext, deps RegistryDeps) (bool, error) {
	if !gatePassedInVars(ctx.Vars, "human_approval") {
		return false, nil
	}
	return planTechnicallyReady(ctx, deps)
}

func gatePassedInVars(vars map[string]any, gate string) bool {
	gates, _ := vars["gates"].(map[string]any)
	if gates == nil {
		return false
	}
	ok, _ := gates[gate].(bool)
	return ok
}

func researchSatisfied(ctx EvalContext, deps RegistryDeps) (bool, error) {
	if phaseSkipped(ctx.Vars, "research") {
		return true, nil
	}
	if BoolVar(ctx.Vars, "research_satisfied") {
		return true, nil
	}
	if gatePassedInVars(ctx.Vars, "research_satisfied") {
		return true, nil
	}
	text, err := planContent(ctx, deps)
	if err != nil {
		return false, err
	}
	// A missing blueprint declares no research requirement.
	return text == "" || !ResearchRequiredText(text), nil
}
