package promptloop

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

// A1: Retired orientation tools dispatch through the real promptloop tool
// boundary, choose literal TOOL_NOT_OFFERED, and emit typed recovery facts
// matching the receiving request's compiled reach for command, independently
// of live native program dispositions.
func TestRetiredOrientationToolsRecoverByRequestReach(t *testing.T) {
	for _, retiredTool := range []string{"summarize", "survey_repo"} {
		if toolcontract.CommandFormTool(retiredTool) {
			t.Fatalf("%s must not remain a live command-form tool", retiredTool)
		}
		if _, ok := toolcontract.RetiredCommandForms(retiredTool); ok {
			t.Fatalf("%s must not remain in live native program dispositions", retiredTool)
		}
		if !toolcontract.RetiredToCommand(retiredTool) {
			t.Fatalf("%s must remain retired with command as public successor", retiredTool)
		}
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
				plan, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: "implement_investigate"}, 1)
				testutil.FailErr(t, "compile implement_investigate surface", err)
				sess := &api.Session{ID: "s-callable", WorkspacePath: t.TempDir()}
				return sess, tools.ToolContext{
					Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: "coordinator"},
					Turn: tools.InvocationTurn{
						TurnSurfaceID:        "implement_investigate",
						TurnOfferedToolNames: plan.ImmediateNames(),
						TurnToolPlan:         plan,
					},
				}
			},
			wantCommandReach:   toolreach.Callable,
			wantRetiredCommand: true,
		},
		{
			name: "coordinator-loadable-successor",
			build: func(t *testing.T) (*api.Session, tools.ToolContext) {
				base, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: "implement_investigate"}, 1)
				testutil.FailErr(t, "compile implement_investigate surface", err)
				immediate := make([]string, 0, len(base.ImmediateNames())+1)
				for _, name := range base.ImmediateNames() {
					if name != "command" {
						immediate = append(immediate, name)
					}
				}
				if !slices.Contains(immediate, "request_tools") {
					immediate = append(immediate, "request_tools")
				}
				deferred := append(base.DeferredNames(), "command")
				plan := toolsurface.Compile(immediate, deferred)
				sess := &api.Session{ID: "s-loadable", WorkspacePath: t.TempDir()}
				return sess, tools.ToolContext{
					Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: "coordinator"},
					Turn: tools.InvocationTurn{
						TurnSurfaceID:        "implement_investigate",
						TurnOfferedToolNames: plan.ImmediateNames(),
						TurnToolPlan:         plan,
					},
				}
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
				plan := loop.Context.compileWorkerToolPlan(t.Context(), sess, []tools.ToolMeta{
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

	for _, retiredTool := range []string{"summarize", "survey_repo"} {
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
				if !slices.Contains(inv.facts.Codes, "TOOL_NOT_OFFERED") {
					t.Fatalf("codes = %v, want literal TOOL_NOT_OFFERED", inv.facts.Codes)
				}
				if len(inv.facts.Feedback) == 0 || inv.facts.Feedback[0].Code != "TOOL_NOT_OFFERED" {
					t.Fatalf("feedback = %+v, want TOOL_NOT_OFFERED", inv.facts.Feedback)
				}
				details := inv.facts.Feedback[0].Details
				gotRetired, _ := details["tool_retired_to_command"].(bool)
				if gotRetired != tc.wantRetiredCommand {
					t.Fatalf("tool_retired_to_command = %v, want %v (details=%+v)", gotRetired, tc.wantRetiredCommand, details)
				}
				if details["tool_loadable"] != false {
					t.Fatalf("retired tool must never be loadable: %+v", details)
				}
				if forms, _ := details["tool_command_forms"].([]string); len(forms) != 0 {
					t.Fatalf("retired orientation tool must not advertise removed native forms: %v", forms)
				}
				if offered, _ := details["offered_tools"].([]string); slices.Contains(offered, retiredTool) {
					t.Fatalf("retired tool %s appeared in offered_tools: %v", retiredTool, offered)
				}
			})
		}
	}
}
