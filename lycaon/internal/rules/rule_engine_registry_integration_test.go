//go:build integration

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

func TestBundledRulesResolveViaRegistry(t *testing.T) {
	configs, err := LoadBundledRuleConfigs()
	testutil.FailErr(t, "LoadBundledRuleConfigs failed", err)
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{})
	testutil.FailErr(t, "build conditions registry", err)
	if err := RegisterRuleConditions(reg); err != nil {
		testutil.FailErr(t, "RegisterRuleConditions failed", err)
	}
	read := EvalContext{EvalContext: conditions.EvalContext{SessionPosture: api.SessionPostureSpec, ToolName: "read"}}
	delegate := EvalContext{EvalContext: conditions.EvalContext{SessionPosture: api.SessionPostureSpec, ToolName: "plan_from_blueprint"}}
	for _, cfg := range configs {
		for _, rule := range cfg.Rules {
			if _, err := MatchWhen(reg, rule.When, read); err != nil {
				t.Errorf("pack rule %q: %v", rule.ID, err)
			}
		}
		_, err := evaluateOrderedRules(reg, cfg.Rules, delegate)
		testutil.FailErr(t, "evaluate bundled rule file", err)
	}
}

func TestSpecRulesDenyDelegationViaRegistryEngine(t *testing.T) {
	cfg := loadSpecRules(t)
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{})
	testutil.FailErr(t, "build conditions registry", err)
	if err := RegisterRuleConditions(reg); err != nil {
		testutil.FailErr(t, "RegisterRuleConditions failed", err)
	}
	out, err := evaluateOrderedRules(reg, cfg.Rules, EvalContext{EvalContext: conditions.EvalContext{SessionPosture: api.SessionPostureSpec, ToolName: "plan_from_blueprint"}})
	testutil.FailErr(t, "engine.Evaluate failed", err)
	if out.Allowed {
		t.Fatal("expected deny")
	}
	if out.Code != policycode.SpecPostureDelegationForbidden {
		t.Fatalf("code = %q", out.Code)
	}
}

// The stub check reads the run's own plan, so its refusal names that file.
func TestStubRefusalNamesTheBoundPlan(t *testing.T) {
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{})
	testutil.FailErr(t, "build conditions registry", err)
	testutil.FailErr(t, "RegisterRuleConditions failed", RegisterRuleConditions(reg))
	bound := settingsoverlay.DirName() + "/blueprints/ship-it.md"
	out, err := evaluateOrderedRules(reg, loadSpecRules(t).Rules, EvalContext{EvalContext: conditions.EvalContext{
		SessionPosture: api.SessionPostureSpec, BlueprintPath: bound,
		ToolName: "task", ToolArgs: map[string]any{"agent_type": "plan-reviewer"}, AllowedAgents: []string{"plan-reviewer"},
	}})
	testutil.FailErr(t, "engine.Evaluate failed", err)
	if out.Code != policycode.SpecPostureStubRequired || !strings.Contains(out.MinRequired, bound) {
		t.Fatalf("code = %q, required = %q, want %q named", out.Code, out.MinRequired, bound)
	}
}
