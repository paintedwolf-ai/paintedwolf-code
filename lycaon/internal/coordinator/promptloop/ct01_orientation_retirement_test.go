package promptloop

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/releasecontract/releasecontracttest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

func retiredCoordinatorContext(t *testing.T, sessionID string, loadableCommand bool) (*api.Session, tools.ToolContext) {
	t.Helper()
	base, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: "implement_investigate"}, 1)
	testutil.FailErr(t, "compile implement_investigate surface", err)
	plan := base
	if loadableCommand {
		immediate := make([]string, 0, len(base.ImmediateNames())+1)
		for _, name := range base.ImmediateNames() {
			if name != "command" {
				immediate = append(immediate, name)
			}
		}
		if !slices.Contains(immediate, "request_tools") {
			immediate = append(immediate, "request_tools")
		}
		plan = toolsurface.Compile(immediate, append(base.DeferredNames(), "command"))
	}
	sess := &api.Session{ID: sessionID, WorkspacePath: t.TempDir()}
	return sess, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: "coordinator"},
		Turn: tools.InvocationTurn{
			TurnSurfaceID:        "implement_investigate",
			TurnOfferedToolNames: plan.ImmediateNames(),
			TurnToolPlan:         plan,
		},
	}
}

// A1: Retired orientation tools dispatch through the real promptloop tool
// boundary, choose literal TOOL_NOT_OFFERED, and emit typed recovery facts
// matching the receiving request's compiled reach for command, independently
// of live native program dispositions.
func TestRetiredOrientationToolsRecoverByRequestReach(t *testing.T) {
	retirementsPath := filepath.Join(filepath.Dir(configlayout.FindModuleRoot()), "schemas", "agent-public-retirements.json")
	raw, err := os.ReadFile(retirementsPath)
	testutil.FailErr(t, "read agent-public-retirements.json", err)
	allRetired, err := releasecontracttest.RetiredToolNames(raw)
	testutil.FailErr(t, "parse agent-public-retirements.json", err)
	if len(allRetired) == 0 {
		t.Fatal("expected non-empty retired tool catalog")
	}
	var retiredTools []string
	for _, name := range allRetired {
		if _, ok := toolcontract.Retired(name); !ok {
			t.Fatalf("%s from agent-public-retirements.json missing from compiled toolcontract.Retired", name)
		}
		if toolcontract.CommandFormTool(name) {
			t.Fatalf("%s must not remain a live command-form tool", name)
		}
		if name == "summarize" || name == "survey_repo" {
			if _, ok := toolcontract.RetiredCommandForms(name); ok {
				t.Fatalf("%s must not remain in live native program dispositions", name)
			}
		}
		retiredTools = append(retiredTools, name)
	}
	if !slices.Contains(retiredTools, "summarize") || !slices.Contains(retiredTools, "survey_repo") {
		t.Fatalf("retired tools missing expected orientation retirements: %v", retiredTools)
	}

	reg := tools.NewDefaultRegistry()
	active := tools.NewMemoryActivation()
	loop := discoveryRecoveryLoop(t, reg, active.Active)

	cases := []struct {
		name               string
		build              func(t *testing.T) (*api.Session, tools.ToolContext)
		wantCommandReach   toolreach.Status
		wantRetiredCommand bool
	}{
		{
			name: "coordinator-callable-successor",
			build: func(t *testing.T) (*api.Session, tools.ToolContext) {
				return retiredCoordinatorContext(t, "s-callable", false)
			},
			wantCommandReach:   toolreach.Callable,
			wantRetiredCommand: true,
		},
		{
			name: "coordinator-loadable-successor",
			build: func(t *testing.T) (*api.Session, tools.ToolContext) {
				return retiredCoordinatorContext(t, "s-loadable", true)
			},
			wantCommandReach:   toolreach.Loadable,
			wantRetiredCommand: true,
		},
		{
			name: "coordinator-rootless-unavailable-successor",
			build: func(t *testing.T) (*api.Session, tools.ToolContext) {
				plan, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: "implement_investigate"}, 0)
				testutil.FailErr(t, "compile rootless surface", err)
				plan = filterToolPlanForRootCount(plan, 0)
				sess := &api.Session{ID: "s-rootless"}
				return sess, tools.ToolContext{
					Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: "coordinator"},
					Turn: tools.InvocationTurn{
						TurnSurfaceID:        "implement_investigate",
						TurnOfferedToolNames: plan.ImmediateNames(),
						TurnToolPlan:         plan,
					},
				}
			},
			wantCommandReach:   toolreach.Absent,
			wantRetiredCommand: false,
		},
		{
			name: "restricted-worker-unavailable-successor",
			build: func(t *testing.T) (*api.Session, tools.ToolContext) {
				sess := &api.Session{
					ID:              "s-worker",
					ParentSessionID: "s-parent",
					AgentType:       "worker_readonly",
					WorkspacePath:   t.TempDir(),
				}
				// Restricted worker profile with command deferred and no request_tools loader.
				plan, _ := loop.Context.compileWorkerToolPlan(t.Context(), newOfferSelection(), sess, []tools.ToolMeta{
					{Name: "recall"},
					{Name: "command", Deferred: true},
				}, nil)
				return sess, tools.ToolContext{
					Identity: tools.InvocationIdentity{
						SessionID:       sess.ID,
						ParentSessionID: sess.ParentSessionID,
						Agent:           sess.AgentType,
					},
					Turn: tools.InvocationTurn{
						TurnOfferedToolNames: plan.ImmediateNames(),
						TurnToolPlan:         plan,
					},
				}
			},
			wantCommandReach:   toolreach.Absent,
			wantRetiredCommand: false,
		},
	}

	for _, retiredTool := range retiredTools {
		retiredToCommand := toolcontract.RetiredToCommand(retiredTool)
		for _, tc := range cases {
			t.Run(retiredTool+"/"+tc.name, func(t *testing.T) {
				sess, tctx := tc.build(t)
				reach := tools.TurnReach(tctx)
				if got := reach.Status(retiredTool); got != toolreach.Absent {
					t.Fatalf("retired tool %s reach = %v, want Absent", retiredTool, got)
				}
				if got := reach.Status("command"); got != tc.wantCommandReach {
					t.Fatalf("command reach = %v, want %v", got, tc.wantCommandReach)
				}

				inv := loop.Tools.executeToolCall(
					t.Context(),
					sess,
					sess.ID,
					"orient on this repository",
					nil,
					api.ToolCall{ID: "call-" + retiredTool, Name: retiredTool, Args: map[string]any{"path": "."}},
					tctx,
					nil,
					0,
					"asst-1",
					api.CoordinatorRunContext{},
				)
				if inv.facts.Outcome != api.ToolResultOutcomeRejected {
					t.Fatalf("outcome = %q, want rejected", inv.facts.Outcome)
				}
				if !slices.Contains(inv.facts.Codes, policycode.ToolNotOffered) {
					t.Fatalf("codes = %v, want literal TOOL_NOT_OFFERED", inv.facts.Codes)
				}
				if len(inv.facts.Feedback) == 0 || inv.facts.Feedback[0].Code != "TOOL_NOT_OFFERED" {
					t.Fatalf("feedback = %+v, want TOOL_NOT_OFFERED", inv.facts.Feedback)
				}
				details := inv.facts.Feedback[0].Details
				gotRetired, _ := details["tool_retired_to_command"].(bool)
				_, hasRetiredForms := toolcontract.RetiredCommandForms(retiredTool)
				wantRetiredCmd := hasRetiredForms || (retiredToCommand && tc.wantRetiredCommand)
				if gotRetired != wantRetiredCmd {
					t.Fatalf("tool_retired_to_command = %v, want %v (details=%+v)", gotRetired, wantRetiredCmd, details)
				}
				if details["tool_loadable"] != false {
					t.Fatalf("retired tool must never be loadable: %+v", details)
				}
				if !hasRetiredForms {
					if forms, _ := details["tool_command_forms"].([]string); len(forms) != 0 {
						t.Fatalf("retired tool %s without native forms must not advertise removed forms: %v", retiredTool, forms)
					}
				}
				if offered, _ := details["offered_tools"].([]string); slices.Contains(offered, retiredTool) {
					t.Fatalf("retired tool %s appeared in offered_tools: %v", retiredTool, offered)
				}
			})
		}
	}
}
