package promptloop

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestOffSurfaceMutatingToolCarriesOrchestrateFacts(t *testing.T) {
	const coordinator = prompts.CoordinatorProfileID
	const park = surface.SurfaceImplementPark
	closed, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: park}, 1)
	testutil.FailErr(t, "CompileToolPlan", err)
	for _, tc := range []struct {
		name, agent, surface, tool string
		plan                       toolsurface.Plan
		want                       string
	}{
		{"mutation", coordinator, park, "write", closed, "COORDINATOR_ORCHESTRATE_WRITE_DENIED"},
		{"worker", "implementer", park, "write", closed, "TOOL_NOT_OFFERED"},
		{"other surface", coordinator, toolcontract.SurfaceImplementInvestigate, "write", closed, "TOOL_NOT_OFFERED"},
		{"uncompiled", coordinator, park, "write", toolsurface.Plan{}, "TOOL_NOT_OFFERED"},
		{"omission", coordinator, park, "write", closed.Promote("write"), "TOOL_NOT_OFFERED"},
		{"deferred", coordinator, park, "write", closed.Defer("write"), "TOOL_NOT_OFFERED"},
		{"nonmutation", coordinator, park, "read", closed, "TOOL_NOT_OFFERED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loop := NewPromptLoopForTest(PromptLoopDeps{})
			sess := &api.Session{ID: "s", AgentType: tc.agent, Posture: api.SessionPostureBuild}
			ctx := tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: tc.agent},
				Turn: tools.InvocationTurn{
					TurnToolPlan: tc.plan, TurnSurfaceID: tc.surface,
					TurnOfferedToolNames: []string{"command"},
					TurnPrograms: toolreach.NewProgramTable(map[string]bool{"sqlite3": true}, nil).
						WithRecordsDatabase(`"$db/records.db"`).
						WithRecordWrites(map[string]bool{"workers.insert": true}),
					WorkersInFlight: 2, ResultsPending: 1, DirectWorkReturns: true,
				},
			}
			call := api.ToolCall{ID: "call", Name: tc.tool}
			got := loop.Tools.executeToolCall(t.Context(), sess, sess.ID, "", nil, call, ctx, nil, 0, "", api.CoordinatorRunContext{})
			if got.invoked || got.receipt != nil || got.reject == nil || got.reject.Code().String() != tc.want {
				t.Fatalf("invoked=%t receipt=%v refusal=%+v want %s", got.invoked, got.receipt, got.reject, tc.want)
			}
			data := refusalDetails(got.reject)
			if tc.want == "COORDINATOR_ORCHESTRATE_WRITE_DENIED" && (data["can_task"] != true || data["workers_in_flight"] != 2 || data["results_pending"] != 1 || data["direct_work_returns"] != true) {
				t.Fatalf("lost live routing facts: %+v", data)
			}
		})
	}
}

func deniedWriteDetails(t *testing.T, history []api.Message, id string) map[string]any {
	t.Helper()
	for _, msg := range history {
		res := msg.ToolResult
		if res != nil && res.ToolCallID == id {
			if res.Outcome != api.ToolResultOutcomeRejected || res.Invocation != nil || len(res.Feedback) == 0 || res.Feedback[0].Code != "COORDINATOR_ORCHESTRATE_WRITE_DENIED" {
				t.Fatalf("unexpected write settlement: %+v", res)
			}
			return res.Feedback[0].Details
		}
	}
	t.Fatalf("missing result for %s", id)
	return nil
}

func TestBatchRefreshesCountsAfterStateChangingTool(t *testing.T) {
	liveState := surface.ImplementSessionState{
		WorkersInFlight:   1,
		PendingOverlayIDs: []string{"job-a"},
		DeliveredJobIDs:   []string{"job-a"},
		WorkersDelivered:  1,
	}
	plan, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: surface.SurfaceImplementOverlayReview}, 1)
	testutil.FailErr(t, "CompileToolPlan", err)

	if !plan.Immediate("command") {
		t.Fatal("no command on the active surface")
	}
	var updates, writes int
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register write", reg.Register("write", func(context.Context, map[string]any, tools.ToolContext) (string, error) { writes++; return "", nil }))
	testutil.FailErr(t, "register command", reg.Register("command", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		updates++
		liveState.WorkersInFlight = 2
		liveState.PendingOverlayIDs = nil
		liveState.DeliveredJobIDs = nil
		liveState.WorkersDelivered = 0
		return `{"ok":true}`, nil
	}))

	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "LoadHintConfigStock", err)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	rejectFmt := guidance.NewStaticRejectFormatter(hints)

	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Tools: reg,
			OrchestrateCounts: func(context.Context, *api.Session) surface.ImplementSessionState {
				return liveState
			},
			RefreshToolContext: func(_ context.Context, _ *api.Session, _ inject.Machine) (tools.ToolContext, error) {
				return tools.ToolContext{
					Identity: tools.InvocationIdentity{SessionID: "s-batch", Agent: prompts.CoordinatorProfileID},
				}, nil
			},
		},
		Projection: ProjectionDeps{
			AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
		},
		Closeout: CloseoutDeps{
			RejectFmt: rejectFmt,
		},
	})
	sess := &api.Session{ID: "s-batch", AgentType: prompts.CoordinatorProfileID, Posture: api.SessionPostureBuild}
	st := &promptLoopTurnState{turnBatchState: turnBatchState{turnToolPlan: plan}}
	st.stampOfferedToolNames([]tools.ToolMeta{{Name: "command"}})
	baseTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: prompts.CoordinatorProfileID},
		Turn: tools.InvocationTurn{
			TurnSurfaceID: surface.SurfaceImplementOverlayReview,
			TurnToolPlan:  plan,
		},
	}
	calls := []api.ToolCall{
		{ID: "c1", Name: "command", Args: map[string]any{"command": "true"}},
		{ID: "c2", Name: "write", Args: map[string]any{"path": "notes.md", "content": "hi"}},
	}
	out, execErr := loop.Batch.executeToolCallsInTurn(t.Context(), sess, sess.ID, calls, baseTC, nil, "go", "", surface.SurfaceImplementOverlayReview, st)
	testutil.FailErr(t, "executeToolCallsInTurn", execErr)

	data := deniedWriteDetails(t, out.history, "c2")
	if updates != 1 || writes != 0 || data["workers_in_flight"] != 2 || data["results_pending"] != 0 {
		t.Fatalf("updates=%d writes=%d refusal=%+v", updates, writes, data)
	}
}

func TestRefreshPreservesWrapupAndSynthesisRoutingState(t *testing.T) {
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "LoadHintConfigStock", err)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	rejectFmt := guidance.NewStaticRejectFormatter(hints)

	hostCycleHistory := []api.Message{{
		Role:    api.MessageRoleUser,
		Kind:    api.MessageKindHostLoopWake,
		Content: surface.HostLoopWakeSentinel,
	}}
	cases := []struct {
		name      string
		runCtx    api.CoordinatorRunContext
		history   []api.Message
		fullState surface.ImplementSessionState
		counts    surface.ImplementSessionState
		wantDWR   bool
	}{
		{
			name:    "wrapup_synthesis_ready_does_not_promise_direct_work",
			history: hostCycleHistory,
			fullState: surface.ImplementSessionState{
				WorkersInFlight:        1,
				WrapupGatesLoaded:      true,
				BatchReadyForSynthesis: true,
				BatchPhase:             "synthesize",
			},
			counts: surface.ImplementSessionState{
				WorkersInFlight: 1,
				BatchPhase:      "synthesize",
			},
			wantDWR: false,
		},
		{
			name:    "wrapup_open_repair_returns_to_investigate",
			history: hostCycleHistory,
			fullState: surface.ImplementSessionState{
				WorkersInFlight:           1,
				WrapupGatesLoaded:         true,
				OpenRepairSinceUserIntent: true,
			},
			counts: surface.ImplementSessionState{
				WorkersInFlight: 1,
			},
			wantDWR: true,
		},
		{
			name:    "declared_orchestrate_mode_never_promises_direct_work",
			runCtx:  api.CoordinatorRunContext{WorkflowID: "wf-1", WorkflowDefaultExecutionMode: surfacecatalog.ExecutionModeOrchestrate},
			history: hostCycleHistory,
			fullState: surface.ImplementSessionState{
				WorkersInFlight: 1,
			},
			counts: surface.ImplementSessionState{
				WorkersInFlight: 1,
			},
			wantDWR: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := &api.Session{ID: "s-" + tc.name, AgentType: prompts.CoordinatorProfileID, Posture: api.SessionPostureBuild}
			// Independently resolve post-settlement turn with full non-worker routing state.
			settled := tc.fullState
			settled.WorkersInFlight = 0
			settled.WorkersDelivered = 0
			settled.DeliveredJobIDs = nil
			settled.PendingOverlayIDs = nil
			postProfile := surface.ResolveTurnProfile(tc.runCtx, sess, tc.history, settled)
			postAdmits := toolcontract.SurfaceAdmitsProductWrites(postProfile.SurfaceID)
			if postAdmits != tc.wantDWR {
				t.Fatalf("independent post-settlement surface %q admits=%v, want %v", postProfile.SurfaceID, postAdmits, tc.wantDWR)
			}

			plan, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: surface.SurfaceImplementPark}, 1)
			testutil.FailErr(t, "CompileToolPlan", err)

			loop := NewPromptLoopForTest(PromptLoopDeps{
				Context: ContextDeps{
					OrchestrateCounts: func(context.Context, *api.Session) surface.ImplementSessionState {
						return tc.counts
					},
				},
				Projection: ProjectionDeps{
					AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
				},
				Closeout: CloseoutDeps{
					RejectFmt: rejectFmt,
				},
			})
			st := &promptLoopTurnState{
				coordinatorFrame:    inject.CoordinatorTurnFrame{RunContext: tc.runCtx},
				turnBatchState:      turnBatchState{turnToolPlan: plan},
				turnImplState:       tc.fullState,
				turnImplStateLoaded: true,
			}
			st.stampOfferedToolNames([]tools.ToolMeta{{Name: "command"}})
			baseTC := tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: prompts.CoordinatorProfileID},
				Turn: tools.InvocationTurn{
					TurnSurfaceID: surface.SurfaceImplementPark,
					TurnToolPlan:  plan,
				},
			}
			out, execErr := loop.Batch.executeToolCallsInTurn(
				t.Context(), sess, sess.ID,
				[]api.ToolCall{{ID: "c-write", Name: "write", Args: map[string]any{"path": "src/a.go", "content": "x"}}},
				baseTC, tc.history, "go", "", surface.SurfaceImplementPark, st,
			)
			testutil.FailErr(t, "executeToolCallsInTurn", execErr)

			data := deniedWriteDetails(t, out.history, "c-write")
			if data["direct_work_returns"] != postAdmits {
				t.Fatalf("refusal %+v disagrees with settled surface %q", data, postProfile.SurfaceID)
			}
		})
	}
}
