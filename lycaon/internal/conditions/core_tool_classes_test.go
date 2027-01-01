package conditions_test

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// Tool-class conditions hold exactly for the tools the catalog declares, for
// every compiled contract and for tools outside the catalog shaped like the
// names a class once matched by prefix.
func TestToolClassConditionsFollowCatalogDeclarations(t *testing.T) {
	t.Parallel()
	reg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "build conditions registry", err)
	cfg, err := nativemanifest.Load()
	testutil.FailErr(t, "load native tool manifest", err)
	var names []string
	for _, row := range cfg.ToolContractRows() {
		names = append(names, row.Tool)
	}
	names = append(names, "state_x", "mcp__srv__state_x", "ext_state_x")
	for _, name := range names {
		declared := cfg.ToolClassesOf(name)
		contract, inCatalog := toolcontract.Lookup(name)
		state := inCatalog && contract.Owner == "workflow_state"
		delegation := slices.Contains(declared, "delegation")
		want := map[string]bool{
			"tool_is_state":      state,
			"tool_is_delegation": delegation,
			"tool_is_task":       slices.Contains(declared, "task_dispatch"),
			"tool_names_agent":   slices.Contains(declared, "task_dispatch"),
			"high_risk_tool":     state || delegation,
		}
		ec := conditions.EvalContext{ToolName: name, ToolArgs: map[string]any{}}
		for id, w := range want {
			got, err := reg.Evaluate(id, ec)
			testutil.FailErr(t, "evaluate "+id, err)
			if got != w {
				t.Errorf("%s(%s) = %v, catalog declares %v", id, name, got, w)
			}
		}
	}
}

// A worker-round call naming an agent is high risk exactly when that agent's
// tool profile grants a tool that changes files or a command that may.
func TestHighRiskFollowsNamedAgentProfile(t *testing.T) {
	t.Parallel()
	reg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "build conditions registry", err)
	agents, err := agentdef.LoadEffective()
	testutil.FailErr(t, "load agents", err)
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	changesFiles := map[string]bool{}
	mutation, err := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	testutil.FailErr(t, "name the mutation effect", err)
	for _, profile := range profiles {
		if profile.ToolAllowed(toolcontract.ToolCommand) && profile.CommandEffects.Allows(mutation) {
			changesFiles[profile.ID] = true
		}
		for tool := range profile.Tools {
			contract, ok := toolcontract.Lookup(tool)
			if ok && contract.Supports(toolcontract.CapabilityFileChange) && profile.ToolAllowed(tool) {
				changesFiles[profile.ID] = true
			}
		}
	}
	cfg, err := nativemanifest.Load()
	testutil.FailErr(t, "load native tool manifest", err)
	for _, row := range cfg.ToolContractRows() {
		tool := row.Tool
		if !toolcontract.IsClass(tool, toolcontract.ClassStartsWorkerRound) || toolcontract.InvocationClassesOf(tool).Delegation {
			continue
		}
		for _, agent := range agents {
			ec := conditions.EvalContext{ToolName: tool, ToolArgs: map[string]any{"agent_type": agent.ID}}
			got, err := reg.Evaluate("high_risk_tool", ec)
			testutil.FailErr(t, "evaluate high_risk_tool", err)
			if want := changesFiles[agent.ToolProfile]; got != want {
				t.Errorf("high_risk_tool(%s, %s) = %v, want %v", tool, agent.ID, got, want)
			}
		}
	}
}
