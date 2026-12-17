package contract

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/rules/rulestest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// specPlanGateCase is one spec-posture deny: its reject code and required phase.
type specPlanGateCase struct {
	name      string
	tool      string
	args      map[string]any
	plan      string
	vars      map[string]any
	phase     string
	wantCode  string
	wantPhase string
}

func TestSpecPlanGateRejectCodesSubset(t *testing.T) {
	engine := rulestest.BundledEngine(t, ruleConditionRegistry(t))
	stubInvalid := ""
	stubComplete := "---\ntitle: Ship it\nresearch_depth: light\n---\n## Goal\n\nx\n\n## Assumptions\n\nx\n\n## Plan implementation scope\n\n**Size:** s\n\n## Plan breaking changes\n\nnone\n\n## Approach\n\nship it\n"
	scopeBreaking := stubComplete
	expandPlan := scopeBreaking + "\n\n## Plan review depth\n\ndual\n\n<!-- lycaon:tasks\n[{\"id\":\"t1\",\"title\":\"Ship\"}]\n-->"
	expandApproved := expandPlan

	stubMissingScope := "---\nresearch_depth: light\n---\n## Goal\n\nx\n\n## Assumptions\n\nx\n\n## Plan breaking changes\n\nnone\n"
	stubMissingBreaking := "---\nresearch_depth: light\n---\n## Goal\n\nx\n\n## Assumptions\n\nx\n\n## Plan implementation scope\n\n**Size:** s\n"
	allowed := []string{"plan-writer", "repo-researcher", "plan-reviewer", "implementer"}

	cases := []specPlanGateCase{
		{"delegation forbidden", "plan_from_blueprint", nil, stubComplete, nil, "", "SPEC_POSTURE_DELEGATION_FORBIDDEN", "1"},
		{"state create stub invalid", toolcontract.ToolStateStart, nil, stubInvalid, nil, "", "SPEC_POSTURE_STATE_FORBIDDEN", "1"},
		{"state create stub valid", toolcontract.ToolStateStart, nil, stubComplete, nil, "", "SPEC_POSTURE_STATE_FORBIDDEN", "2"},
		{"plan writer stub invalid", "task", map[string]any{"agent_type": "plan-writer"}, stubInvalid, nil, "", "SPEC_POSTURE_STUB_REQUIRED", "1"},
		{"task stub invalid", "task", map[string]any{"agent_type": "repo-researcher"}, stubInvalid, nil, "", "SPEC_POSTURE_STUB_REQUIRED", "1"},
		{"implementer forbidden", "task", map[string]any{"agent_type": "implementer"}, expandPlan, nil, "", "SPEC_POSTURE_IMPLEMENT_FORBIDDEN", "6"},
		{"handoff stub invalid", toolcontract.ToolHandoffReserve, nil, stubInvalid, nil, "", "SPEC_POSTURE_HANDOFF_FORBIDDEN", "1"},
		{"handoff not ready", toolcontract.ToolHandoffReserve, nil, scopeBreaking, nil, "", "SPEC_POSTURE_HANDOFF_FORBIDDEN", "6"},
		{"scope required research", "task", map[string]any{"agent_type": "repo-researcher"}, stubMissingScope, nil, "", "SPEC_POSTURE_STUB_REQUIRED", "1"},
		{"breaking required research", "task", map[string]any{"agent_type": "repo-researcher"}, stubMissingBreaking, nil, "", "SPEC_POSTURE_STUB_REQUIRED", "1"},
		{"research phase skipped", "task", map[string]any{"agent_type": "repo-researcher"}, scopeBreaking, runstate.SetHostVar(nil, "phase_skipped.research", true), "", "SPEC_POSTURE_PHASE_SKIPPED", "2"},
		{"stub required critic incomplete", "task", map[string]any{"agent_type": "plan-reviewer"}, "## Goal\n\nx\n", runstate.SetHostVar(nil, "phase_skipped.research", true), "", "SPEC_POSTURE_STUB_REQUIRED", "1"},
		{"review depth required", "task", map[string]any{"agent_type": "plan-reviewer"}, scopeBreaking, runstate.SetHostVar(nil, "phase_skipped.research", true), "", "SPEC_POSTURE_REVIEW_DEPTH_REQUIRED", "4"},
		{"research required before critic", "task", map[string]any{"agent_type": "plan-reviewer"}, expandPlan, nil, "expand", "SPEC_POSTURE_RESEARCH_REQUIRED", "2"},
		{"critic phase skipped", "task", map[string]any{"agent_type": "plan-reviewer"}, expandPlan, runstate.SetHostVar(runstate.SetHostVar(nil, "phase_skipped.review", true), "research_satisfied", true), "", "SPEC_POSTURE_PHASE_SKIPPED", "5"},
		{"handoff not approved", toolcontract.ToolHandoffReserve, nil, expandApproved, nil, "approve", "SPEC_POSTURE_HANDOFF_FORBIDDEN", "6"},
		{"research stub required", "task", map[string]any{"agent_type": "repo-researcher"}, stubInvalid, nil, "", "SPEC_POSTURE_STUB_REQUIRED", "1"},
		{"critic stub required", "task", map[string]any{"agent_type": "plan-reviewer"}, stubInvalid, nil, "", "SPEC_POSTURE_STUB_REQUIRED", "1"},
		{"disallowed agent", "task", map[string]any{"agent_type": "outsider"}, stubComplete, nil, "", "DISALLOWED_AGENT", ""},
	}
	ctx := context.Background()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := engine.Evaluate(ctx, rules.EvalContext{EvalContext: conditions.EvalContext{SessionPosture: api.SessionPostureSpec, Phase: tc.phase, ToolName: tc.tool, ToolArgs: tc.args, PlanContent: tc.plan, Vars: tc.vars, AllowedAgents: allowed}})
			contractcheck.FailErr(t, "engine.Evaluate failed", err)
			if out.Allowed {
				t.Fatal("expected deny")
			}
			if out.Code.String() != tc.wantCode && out.RejectCode.String() != tc.wantCode {
				t.Fatalf("code = %q reject = %q want %q", out.Code, out.RejectCode, tc.wantCode)
			}
			if tc.wantPhase != "" && out.PhaseRequired != tc.wantPhase {
				t.Fatalf("phase_required = %q want %q", out.PhaseRequired, tc.wantPhase)
			}
		})
	}
}

// shippedPlanMilestones is the declaration of the current shipped plan workflow.
func shippedPlanMilestones(t *testing.T) guidance.PlanMilestones {
	t.Helper()
	reg, err := workflowdef.RegistryFromDirs("")
	contractcheck.FailErr(t, "workflowdef.RegistryFromDirs failed", err)
	for _, m := range reg.List() {
		if m.ID == "plan" && !m.Retired {
			return m.PlanMilestones
		}
	}
	t.Fatal("shipped plan workflow not found")
	return nil
}

func TestSpecDelegateDenyCarriesPlanProgress(t *testing.T) {
	engine := rulestest.BundledEngine(t, ruleConditionRegistry(t))
	plan := "---\nresearch_depth: none\n---\n## Goal\n\nx\n\n## Assumptions\n\nx\n"
	progress, err := guidance.ComputePlanProgress(shippedPlanMilestones(t), plan, nil, guidance.DispatchSnapshot{})
	contractcheck.FailErr(t, "guidance.ComputePlanProgress failed", err)
	out, err := engine.Evaluate(context.Background(), rules.EvalContext{EvalContext: conditions.EvalContext{SessionPosture: api.SessionPostureSpec, ToolName: "plan_from_blueprint", PlanContent: plan}, PlanProgress: progress})
	contractcheck.FailErr(t, "engine.Evaluate failed", err)
	if out.Allowed || out.Code != policycode.SpecPostureDelegationForbidden {
		t.Fatalf("outcome = %+v", out)
	}
	if out.PhaseRequired == "" {
		t.Fatal("expected phase_required on deny outcome")
	}
}

func TestSpecPlanGateAllowsCriticOnReview(t *testing.T) {
	engine := rulestest.BundledEngine(t, ruleConditionRegistry(t))
	expandPlan := "---\ntitle: Ship it\nresearch_depth: light\n---\n## Goal\n\nx\n\n## Assumptions\n\nx\n\n## Plan implementation scope\n\n**Size:** s\n\n## Plan breaking changes\n\nnone\n\n## Approach\n\nship it\n\n## Plan review depth\n\ndual\n\n<!-- lycaon:tasks\n[{\"id\":\"t1\",\"title\":\"Ship\"}]\n-->"
	allowed := []string{"plan-writer", "repo-researcher", "plan-reviewer", "implementer"}
	out, err := engine.Evaluate(context.Background(), rules.EvalContext{EvalContext: conditions.EvalContext{SessionPosture: api.SessionPostureSpec, Phase: "review", ReviewLoopActive: true, ToolName: "task", ToolArgs: map[string]any{"agent_type": "plan-reviewer"}, PlanContent: expandPlan, AllowedAgents: allowed}})
	contractcheck.FailErr(t, "engine.Evaluate failed", err)
	if !out.Allowed {
		t.Fatalf("expected allow on review; code=%q message=%q", out.Code, out.Message)
	}
}
