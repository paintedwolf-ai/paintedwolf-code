package rules

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// The stub check reads the run's own plan, so its refusal names that file.
func TestStubRefusalNamesTheBoundPlan(t *testing.T) {
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{})
	testutil.FailErr(t, "build conditions registry", err)
	testutil.FailErr(t, "RegisterRuleConditions failed", RegisterRuleConditions(reg))
	bound := settingsoverlay.DirName() + "/blueprints/ship-it.md"
	out, err := evaluateOrderedRules(t.Context(), reg, loadSpecRules(t).Rules, EvalContext{EvalContext: conditions.EvalContext{
		SessionPosture: api.SessionPostureSpec, BlueprintPath: bound,
		ToolName: "task", ToolArgs: map[string]any{"agent_type": "plan-reviewer"}, AllowedAgents: []string{"plan-reviewer"},
	}})
	testutil.FailErr(t, "engine.Evaluate failed", err)
	if out.Code != policycode.SpecPostureStubRequired || !strings.Contains(out.MinRequired, bound) {
		t.Fatalf("code = %q, required = %q, want %q named", out.Code, out.MinRequired, bound)
	}
}
