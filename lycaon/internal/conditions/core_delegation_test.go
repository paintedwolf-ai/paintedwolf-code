package conditions_test

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
)

func TestCoreToolPredicates(t *testing.T) {
	reg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "build conditions registry", err)
	ec := conditions.EvalContext{
		ToolName: "write",
		ToolArgs: map[string]any{},
	}
	ok, err := reg.Evaluate("tool_is_write", ec)
	if err != nil || !ok {
		t.Fatalf("tool_is_write = %v err=%v", ok, err)
	}
	ec.ToolName = "command"
	ok, err = reg.Evaluate("tool_is_command", ec)
	if err != nil || !ok {
		t.Fatalf("tool_is_command = %v err=%v", ok, err)
	}
	ec.ToolName = "workers.insert"
	ec.ToolArgs = map[string]any{"agent_type": "implementer"}
	ok, err = reg.Evaluate("high_risk_tool", ec)
	if err != nil || !ok {
		t.Fatalf("high_risk_tool implementer = %v err=%v", ok, err)
	}
	ec.ToolName = "instructions.insert"
	ok, err = reg.Evaluate("high_risk_tool", ec)
	if err != nil || !ok {
		t.Fatalf("high_risk_tool instructions.insert to implementer = %v err=%v", ok, err)
	}
	ok, err = reg.Evaluate("tool_is_delegation", ec)
	if err != nil || ok {
		t.Fatalf("tool_is_delegation instructions.insert = %v err=%v want false", ok, err)
	}
	ec.ToolArgs = map[string]any{"agent_type": "path-explorer"}
	ok, err = reg.Evaluate("high_risk_tool", ec)
	if err != nil || ok {
		t.Fatalf("high_risk_tool instructions.insert to a reader = %v err=%v want false", ok, err)
	}
	ec.ToolName = "blueprint_plans.insert"
	ok, err = reg.Evaluate("high_risk_tool", ec)
	if err != nil || !ok {
		t.Fatalf("high_risk_tool blueprint_plans.insert = %v err=%v", ok, err)
	}
	ok, err = reg.Evaluate("tool_is_delegation", ec)
	if err != nil || !ok {
		t.Fatalf("tool_is_delegation blueprint_plans.insert = %v err=%v", ok, err)
	}
	ec.ToolName = "delegate_dispatch"
	ok, err = reg.Evaluate("tool_is_delegation", ec)
	if err != nil || ok {
		t.Fatalf("tool_is_delegation delegate_dispatch = %v err=%v want false", ok, err)
	}
	ok, err = reg.Evaluate("high_risk_tool", ec)
	if err != nil || ok {
		t.Fatalf("high_risk_tool delegate_dispatch = %v err=%v want false", ok, err)
	}
}

func TestCoreSpawnGuards(t *testing.T) {
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{})
	testutil.FailErr(t, "build conditions registry", err)
	ec := conditions.EvalContext{
		Ctx:           context.Background(),
		SessionID:     "sess-1",
		ToolName:      "workers.insert",
		ToolArgs:      map[string]any{"agent_type": "blocked-agent"},
		AllowedAgents: []string{"writer"},
	}
	ok, err := reg.Evaluate("disallowed_agent", ec)
	if err != nil || !ok {
		t.Fatalf("disallowed_agent = %v err=%v", ok, err)
	}
	for _, name := range []string{"doom_loop_exceeded", "grounding_blocked"} {
		ok, err := reg.Evaluate(name, ec)
		if err != nil || ok {
			t.Fatalf("%s = %v err=%v, want false with nil error", name, ok, err)
		}
	}
	if _, err := reg.Evaluate("unregistered_spawn_guard", ec); err == nil {
		t.Fatal("unregistered predicate must return an error")
	}
}

func TestCoreHostGuards(t *testing.T) {
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{
		ApprovalDenied: func(context.Context, string) (bool, error) { return true, nil },
	})
	testutil.FailErr(t, "build conditions registry", err)
	ec := conditions.EvalContext{Ctx: context.Background(), SessionID: "sess-1", Vars: map[string]any{"iteration_cap_near": true}}
	for _, id := range []string{"approval_denied", "iteration_cap_near"} {
		ok, err := reg.Evaluate(id, ec)
		if err != nil || !ok {
			t.Fatalf("%s = %v err=%v", id, ok, err)
		}
	}
}

func TestCoreAgentIsPredicate(t *testing.T) {
	reg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "build conditions registry", err)
	ec := conditions.EvalContext{
		ToolName: "task",
		ToolArgs: map[string]any{"agent_type": "PlanWriter"},
	}
	ok, err := reg.Evaluate("agent_is:planwriter", ec)
	if err != nil || !ok {
		t.Fatalf("agent_is = %v err=%v", ok, err)
	}
}
