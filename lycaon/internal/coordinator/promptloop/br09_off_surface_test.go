package promptloop

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBR09OffSurfaceMutatingToolCarriesOrchestrateFacts(t *testing.T) {
	for _, surf := range []string{
		surface.SurfaceImplementPark,
		surface.SurfaceImplementDispatch,
		surface.SurfaceImplementOverlayReview,
	} {
		plan, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: surf}, 1)
		testutil.FailErr(t, "CompileToolPlan "+surf, err)
		for _, dwr := range []bool{false, true} {
			loop := NewPromptLoopForTest(PromptLoopDeps{})
			sess := &api.Session{ID: "s-br09", AgentType: prompts.CoordinatorProfileID, Posture: api.SessionPostureBuild}
			tctx := tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: prompts.CoordinatorProfileID},
				Turn: tools.InvocationTurn{
					TurnSurfaceID:        surf,
					TurnToolPlan:         plan,
					TurnOfferedToolNames: plan.ImmediateNames(),
					WorkersInFlight:      2,
					ResultsPending:       1,
					DirectWorkReturns:    dwr,
				},
			}
			code := offSurfaceCode("write", surf)
			if code != "COORDINATOR_ORCHESTRATE_WRITE_DENIED" {
				t.Fatalf("%s: offSurfaceCode(write) = %q, want COORDINATOR_ORCHESTRATE_WRITE_DENIED", surf, code)
			}
			ref := loop.Tools.rejectToolOccurrence(t.Context(), sess, api.ToolCall{ID: "tc-1", Name: "write"}, tctx, code, nil)
			if ref == nil || ref.Code() != "COORDINATOR_ORCHESTRATE_WRITE_DENIED" {
				t.Fatalf("%s: refusal = %+v, want COORDINATOR_ORCHESTRATE_WRITE_DENIED", surf, ref)
			}
			tr := toolrejection.AsToolReject(ref)
			if tr == nil {
				t.Fatalf("%s: refusal missing structured ToolReject cause", surf)
			}
			if tr.Data["workers_in_flight"] != 2 || tr.Data["results_pending"] != 1 || tr.Data["direct_work_returns"] != dwr {
				t.Fatalf("%s: data = %+v, want workers_in_flight=2 results_pending=1 direct_work_returns=%v", surf, tr.Data, dwr)
			}
			if tr.Data["can_task"] != true {
				t.Fatalf("%s: can_task = %v, want true (task is on floor)", surf, tr.Data["can_task"])
			}
		}
	}
}

func TestBR09BatchRefreshesCountsAfterStateChangingTool(t *testing.T) {
	// Start with 1 worker in flight and 1 pending overlay (job-a), plus RefreshToolContext wired.
	// Tool 1 is a state-changing tool that starts a second worker and lands job-a,
	// leaving 2 workers in flight and 0 results pending.
	// Tool 2 is a refused off-surface write call in the SAME batch.
	// Tool 2 must observe the live post-Tool-1 counts (workers_in_flight=2, results_pending=0),
	// NOT the stale batch-start counts (1, 1).
	liveState := surface.ImplementSessionState{
		WorkersInFlight:   1,
		PendingOverlayIDs: []string{"job-a"},
		DeliveredJobIDs:   []string{"job-a"},
		WorkersDelivered:  1,
	}
	plan, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: surface.SurfaceImplementOverlayReview}, 1)
	testutil.FailErr(t, "CompileToolPlan", err)

	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register update_progress", reg.Register("update_progress", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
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
		Tools: ToolsDeps{
			BeforeToolRun: func(_ context.Context, _ *api.Session, _ []api.Message, tool string, _ map[string]any) (string, bool, error) {
				if tool == "update_progress" {
					liveState.WorkersInFlight = 2
					liveState.PendingOverlayIDs = nil
					liveState.DeliveredJobIDs = nil
					liveState.WorkersDelivered = 0
					return `{"ok":true}`, true, nil
				}
				return "", false, nil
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
	st := &promptLoopTurnState{
		turnToolPlan:     plan,
		offeredToolNames: nil, // leave nil so offSurfaceCode handles the off-surface write call
	}
	baseTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: prompts.CoordinatorProfileID},
		Turn: tools.InvocationTurn{
			TurnSurfaceID: surface.SurfaceImplementOverlayReview,
			TurnToolPlan:  plan,
		},
	}
	calls := []api.ToolCall{
		{ID: "c1", Name: "update_progress", Args: map[string]any{}},
		{ID: "c2", Name: "write", Args: map[string]any{"path": "Books/ch1.md", "content": "hi"}},
	}
	out, execErr := loop.Batch.executeToolCallsInTurn(t.Context(), sess, sess.ID, calls, baseTC, nil, "go", "", surface.SurfaceImplementOverlayReview, st)
	testutil.FailErr(t, "executeToolCallsInTurn", execErr)

	// Find the tool result for c2 (write).
	var found bool
	for _, msg := range out.history {
		if msg.ToolResult != nil && msg.ToolResult.ToolCallID == "c2" {
			found = true
			if !strings.Contains(msg.Content, "COORDINATOR_ORCHESTRATE_WRITE_DENIED") {
				t.Fatalf("c2 content = %q, want COORDINATOR_ORCHESTRATE_WRITE_DENIED", msg.Content)
			}
			// Verify live delivery-time counts: 2 worker(s) running, 0 result(s).
			if !strings.Contains(msg.Content, "2 worker(s) running, 0 result(s)") {
				t.Fatalf("c2 content did not carry refreshed delivery-time counts (2 running, 0 pending):\n%s", msg.Content)
			}
		}
	}
	if !found {
		t.Fatalf("missing tool result for c2 in history: %+v", out.history)
	}
}

func TestBR09RefreshPreservesWrapupAndSynthesisRoutingState(t *testing.T) {
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "LoadHintConfigStock", err)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	rejectFmt := guidance.NewStaticRejectFormatter(hints)

	// Host-cycle turn where wrapup gates are loaded and batch is ready for synthesis
	// (e.g. a synthesis-bound turn), while a worker is still in flight.
	// CountsForSession returns ONLY worker/overlay counts (WrapupGatesLoaded=false,
	// BatchReadyForSynthesis=false). The turn's full state has WrapupGatesLoaded=true,
	// BatchReadyForSynthesis=true. After workers settle, ResolveTurnProfile routes to
	// implement_synthesis (not implement_investigate), so direct_work_returns MUST be false.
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
			runCtx:  api.CoordinatorRunContext{WorkflowID: "wf-1", WorkflowDefaultExecutionMode: surface.ExecutionModeFamilyOrchestrate},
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
			postAdmits := surface.SurfaceAdmitsProductWrites(postProfile.SurfaceID)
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
				turnToolPlan:        plan,
				turnImplState:       tc.fullState,
				turnImplStateLoaded: true,
			}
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

			var body string
			for _, msg := range out.history {
				if msg.ToolResult != nil && msg.ToolResult.ToolCallID == "c-write" {
					body = msg.Content
					break
				}
			}
			if !strings.Contains(body, "Code: COORDINATOR_ORCHESTRATE_WRITE_DENIED") {
				t.Fatalf("missing COORDINATOR_ORCHESTRATE_WRITE_DENIED:\n%s", body)
			}
			hasReturnClause := strings.Contains(body, "You work directly again when no worker is running and no result is waiting.")
			if hasReturnClause != postAdmits {
				t.Fatalf("delivered refusal return clause=%v disagrees with independent post-settlement surface %q (admits=%v):\n%s",
					hasReturnClause, postProfile.SurfaceID, postAdmits, body)
			}
		})
	}
}
