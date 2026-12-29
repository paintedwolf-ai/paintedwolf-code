package rules_test

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/rules/rulestest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPostureRuleEngineSpecDeniesDelegation(t *testing.T) {
	engine := newBundledPostureEngine(t)
	out, err := engine.Evaluate(context.Background(), rules.EvalContext{EvalContext: conditions.EvalContext{SessionPosture: api.SessionPostureSpec, ToolName: "plan_from_blueprint"}})
	testutil.FailErr(t, "engine.Evaluate failed", err)
	if out.Allowed {
		t.Fatal("expected deny")
	}
	if out.Code != policycode.SpecPostureDelegationForbidden {
		t.Fatalf("code = %q", out.Code)
	}
}

func TestPostureRuleEngineBuildAllowsDelegation(t *testing.T) {
	engine := newBundledPostureEngine(t)
	out, err := engine.Evaluate(context.Background(), rules.EvalContext{EvalContext: conditions.EvalContext{SessionPosture: api.SessionPostureBuild, ToolName: "plan_from_blueprint"}})
	testutil.FailErr(t, "engine.Evaluate failed", err)
	if !out.Allowed {
		t.Fatalf("expected allow, got deny %q", out.Code)
	}
}

func TestPostureRuleEngineBuildDeniesDisallowedAgent(t *testing.T) {
	engine := newBundledPostureEngine(t)
	out, err := engine.Evaluate(context.Background(), rules.EvalContext{EvalContext: conditions.EvalContext{SessionPosture: api.SessionPostureBuild, ToolName: "task", ToolArgs: map[string]any{"agent_type": "not-in-allowlist"}, AllowedAgents: []string{"implementer", "plan-writer"}}})
	testutil.FailErr(t, "engine.Evaluate failed", err)
	if out.Allowed {
		t.Fatal("expected deny")
	}
	if out.Code != policycode.DisallowedAgent {
		t.Fatalf("code = %q", out.Code)
	}
}

func TestPostureRuleEngineOrchestrateDeniesPlanWriter(t *testing.T) {
	engine := newBundledPostureEngine(t)
	out, err := engine.Evaluate(context.Background(), rules.EvalContext{EvalContext: conditions.EvalContext{SessionPosture: api.SessionPostureOrchestrate, ToolName: "task", ToolArgs: map[string]any{"agent_type": "plan-writer"}}})
	testutil.FailErr(t, "engine.Evaluate failed", err)
	if out.Allowed {
		t.Fatal("expected deny")
	}
	if out.Code != policycode.OrchestratePostureNoPlanWriter {
		t.Fatalf("code = %q", out.Code)
	}
}

func TestPostureRuleEngineVetDeniesDelegation(t *testing.T) {
	engine := newBundledPostureEngine(t)
	out, err := engine.Evaluate(context.Background(), rules.EvalContext{EvalContext: conditions.EvalContext{SessionPosture: api.SessionPostureVet, ToolName: "plan_from_blueprint"}})
	testutil.FailErr(t, "engine.Evaluate failed", err)
	if out.Allowed {
		t.Fatal("expected deny")
	}
	if out.Code != policycode.VetPostureDelegationForbidden {
		t.Fatalf("code = %q", out.Code)
	}
}

// A vet turn resolves to an observe_ surface that offers no write, so the rule
// plane does not answer writes.
func TestPostureRuleEngineVetLeavesWriteToTheSurface(t *testing.T) {
	engine := newBundledPostureEngine(t)
	out, err := engine.Evaluate(context.Background(), rules.EvalContext{EvalContext: conditions.EvalContext{SessionPosture: api.SessionPostureVet, ToolName: "write"}})
	testutil.FailErr(t, "engine.Evaluate failed", err)
	if !out.Allowed {
		t.Fatalf("vet write denied by a rule (code %q); the surface owns that boundary", out.Code)
	}
}

func TestPostureRuleEngineUnknownPostureFailClosed(t *testing.T) {
	engine := newBundledPostureEngine(t)
	out, err := engine.Evaluate(context.Background(), rules.EvalContext{EvalContext: conditions.EvalContext{SessionPosture: "", ToolName: "plan_from_blueprint"}})
	testutil.FailErr(t, "engine.Evaluate failed", err)
	if out.Allowed {
		t.Fatal("expected deny for unresolved posture")
	}
	if out.Code != policycode.SpecPostureUnresolved {
		t.Fatalf("code = %q", out.Code)
	}
}

func TestPostureRuleEngineUsesBuildRulesNotSpec(t *testing.T) {
	engine := newBundledPostureEngine(t)
	out, err := engine.Evaluate(context.Background(), rules.EvalContext{EvalContext: conditions.EvalContext{SessionPosture: api.SessionPostureBuild, ToolName: "write"}})
	testutil.FailErr(t, "engine.Evaluate failed", err)
	if !out.Allowed {
		t.Fatalf("build posture should not apply vet write rule, got %q", out.Code)
	}
}

func TestPostureRuleEngineAppendsManifestRules(t *testing.T) {
	engine := newBundledPostureEngine(t)
	out, err := engine.Evaluate(context.Background(), rules.EvalContext{EvalContext: conditions.EvalContext{SessionPosture: api.SessionPostureBuild, ToolName: "plan_from_blueprint"}, PostureRules: []string{"config/packs/painted-wolf/platform/host/posture-rules/build.yaml"}, ManifestRules: []string{"config/packs/painted-wolf/platform/host/posture-rules/spec.yaml"}})
	testutil.FailErr(t, "engine.Evaluate failed", err)
	if !out.Allowed {
		t.Fatalf("build posture should not apply spec delegation rule, got %q", out.Code)
	}

	deny, err := engine.Evaluate(context.Background(), rules.EvalContext{EvalContext: conditions.EvalContext{SessionPosture: api.SessionPostureSpec, ToolName: "plan_from_blueprint"}, PostureRules: []string{"config/packs/painted-wolf/platform/host/posture-rules/spec.yaml"}, ManifestRules: []string{"config/packs/painted-wolf/platform/host/posture-rules/spec.yaml"}})
	testutil.FailErr(t, "engine.Evaluate failed", err)
	if deny.Allowed {
		t.Fatal("expected spec delegation deny with deduped manifest rules")
	}
	if deny.Code != policycode.SpecPostureDelegationForbidden {
		t.Fatalf("code = %q", deny.Code)
	}
}

func TestPostureRuleEngineManifestRuleChangesDecisionIndependently(t *testing.T) {
	engine := newBundledPostureEngine(t)
	ctx := context.Background()
	postureRules := []string{"config/packs/painted-wolf/platform/host/posture-rules/build.yaml"}
	manifestRules := []string{"config/packs/painted-wolf/platform/host/posture-rules/coordinator.yaml"}

	// Same posture and paused workflow WITHOUT manifest rules allows workflow_advance.
	withoutManifest, err := engine.Evaluate(ctx, rules.EvalContext{
		EvalContext: conditions.EvalContext{
			SessionPosture: api.SessionPostureBuild,
			ToolName:       "workflow_advance",
			RunStatus:      api.WorkflowRunStatusPaused,
		},
		PostureRules: postureRules,
	})
	testutil.FailErr(t, "evaluate without manifest rules", err)
	if !withoutManifest.Allowed {
		t.Fatalf("build posture without manifest rules denied workflow_advance: code=%q", withoutManifest.Code)
	}

	// Attaching coordinator manifest rules flips the decision to WORKFLOW_ADVANCE_INACTIVE.
	withManifest, err := engine.Evaluate(ctx, rules.EvalContext{
		EvalContext: conditions.EvalContext{
			SessionPosture: api.SessionPostureBuild,
			ToolName:       "workflow_advance",
			RunStatus:      api.WorkflowRunStatusPaused,
		},
		PostureRules:  postureRules,
		ManifestRules: manifestRules,
	})
	testutil.FailErr(t, "evaluate with manifest rules on paused run", err)
	if withManifest.Allowed {
		t.Fatal("expected coordinator manifest rule to deny workflow_advance when workflow is paused")
	}
	if withManifest.Code != policycode.WorkflowAdvanceInactive {
		t.Fatalf("code = %q, want %q", withManifest.Code, policycode.WorkflowAdvanceInactive)
	}

	// Running workflow control with the same manifest rules remains allowed.
	runningControl, err := engine.Evaluate(ctx, rules.EvalContext{
		EvalContext: conditions.EvalContext{
			SessionPosture: api.SessionPostureBuild,
			ToolName:       "workflow_advance",
			RunStatus:      api.WorkflowRunStatusRunning,
		},
		PostureRules:  postureRules,
		ManifestRules: manifestRules,
	})
	testutil.FailErr(t, "evaluate with manifest rules on running run", err)
	if !runningControl.Allowed {
		t.Fatalf("running workflow control denied workflow_advance: code=%q", runningControl.Code)
	}
}

func TestPostureEngineEachRulesFileDenyRuleReachable(t *testing.T) {
	engine := newBundledPostureEngine(t)
	ctx := context.Background()
	cases := []struct {
		posture api.SessionPosture
		tool    string
		args    map[string]any
		allowed []string
		code    string
	}{
		{api.SessionPostureSpec, "plan_from_blueprint", nil, nil, "SPEC_POSTURE_DELEGATION_FORBIDDEN"},
		{api.SessionPostureBuild, "task", map[string]any{"agent_type": "sentinel"}, []string{"implementer"}, "DISALLOWED_AGENT"},
		{api.SessionPostureOrchestrate, "task", map[string]any{"agent_type": "plan-writer"}, nil, "ORCHESTRATE_POSTURE_NO_PLAN_WRITER"},
		{api.SessionPostureVet, "plan_from_blueprint", nil, nil, "VET_POSTURE_DELEGATION_FORBIDDEN"},
	}
	for _, tc := range cases {
		t.Run(string(tc.posture)+"/"+tc.tool, func(t *testing.T) {
			out, err := engine.Evaluate(ctx, rules.EvalContext{EvalContext: conditions.EvalContext{SessionPosture: tc.posture, ToolName: tc.tool, ToolArgs: tc.args, AllowedAgents: tc.allowed}})
			testutil.FailErr(t, "engine.Evaluate failed", err)
			if out.Allowed {
				t.Fatal("expected deny")
			}
			if out.Code.String() != tc.code {
				t.Fatalf("code = %q want %q", out.Code, tc.code)
			}
		})
	}
}

func newBundledPostureEngine(t *testing.T) *rules.PostureRuleEngine {
	t.Helper()
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{})
	testutil.FailErr(t, "build conditions registry", err)
	if err := rules.RegisterRuleConditions(reg); err != nil {
		testutil.FailErr(t, "register rule conditions", err)
	}
	return rulestest.BundledEngine(t, reg)
}
