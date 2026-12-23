package hoststate_test

import (
	"context"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

func TestBR09ProductionRefusalProducerMatchesHostStateDirectWorkReturns(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	states, err := hoststate.CoordinatorStates(t.Context())
	contractcheck.FailErr(t, "CoordinatorStates", err)

	hints, err := guidance.LoadHintConfigStock()
	contractcheck.FailErr(t, "LoadHintConfigStock", err)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	rejectFmt := guidance.NewStaticRejectFormatter(hints)

	enumerated := 0
	delivered := 0
	seenDWR := map[bool]int{}
	seenSurface := map[string]int{}

	for _, st := range states {
		if st.Excluded {
			continue
		}
		if surfacecatalog.ExecutionMode(st.TurnProfile.SurfaceID) != surfacecatalog.ExecutionModeOrchestrate {
			continue
		}
		enumerated++

		checkDeniedWrite(t, st, st, rejectFmt)
		delivered++
		seenDWR[st.DirectWorkReturns]++
		seenSurface[st.TurnProfile.SurfaceID]++
	}

	if enumerated == 0 || delivered != enumerated {
		t.Fatalf("enumerated=%d delivered=%d, want non-zero and equal", enumerated, delivered)
	}
	if seenDWR[true] == 0 || seenDWR[false] == 0 {
		t.Fatalf("production parity sweep must cover both direct_work_returns polarities: %+v", seenDWR)
	}
	if seenSurface[surface.SurfaceImplementOverlayReview] == 0 || seenSurface[surface.SurfaceImplementPark] == 0 {
		t.Fatalf("production parity sweep missing expected orchestrate surfaces: %+v", seenSurface)
	}
	t.Logf("BR09 real-dispatch production refusal parity: enumerated=%d delivered=%d dwr=%v surfaces=%v",
		enumerated, delivered, seenDWR, seenSurface)
}

func TestBR09DispatchTracksAssembledSurface(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	states, err := hoststate.CoordinatorStates(t.Context())
	contractcheck.FailErr(t, "CoordinatorStates", err)
	hints, err := guidance.LoadHintConfigStock()
	contractcheck.FailErr(t, "LoadHintConfigStock", err)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	formatter := guidance.NewStaticRejectFormatter(hints)
	find := func(surfaceID string) hoststate.CoordinatorState {
		t.Helper()
		for _, st := range states {
			if !st.Excluded && st.TurnProfile.SurfaceID == surfaceID && st.SessionMode == api.SessionModeAgent && st.Posture == api.SessionPostureBuild && st.WorkflowState == hoststate.WorkflowActivePhase {
				return st
			}
		}
		t.Fatalf("no active build state for %s", surfaceID)
		return hoststate.CoordinatorState{}
	}
	investigate, dispatch := find("implement_investigate"), find(surface.SurfaceImplementDispatch)
	t.Run("enter orchestration", func(t *testing.T) { checkDeniedWrite(t, investigate, dispatch, formatter) })
	t.Run("leave orchestration", func(t *testing.T) { checkDeniedWrite(t, dispatch, investigate, formatter) })
}

type preliminaryFrame struct{ frame inject.CoordinatorTurnFrame }

func (src preliminaryFrame) BuildCoordinatorTurnFrame(context.Context, string, *api.Session) (inject.CoordinatorTurnFrame, error) {
	return src.frame, nil
}

func checkDeniedWrite(t *testing.T, initial, st hoststate.CoordinatorState, formatter *guidance.StaticRejectFormatter) {
	t.Helper()
	call := api.ToolCall{ID: "c-write", Name: "write", Args: map[string]any{"path": "src/main.go", "content": "x"}}
	model := &recordingLLMClient{firstCalls: []api.ToolCall{call}}
	deps, sess, frame := coordinatorSeam(t, st, model)
	before := frame
	before.RunContext = initial.RunContext
	before.SessionState = &initial.ImplementState
	deps.Context.CoordinatorFrame = preliminaryFrame{before}
	var surfaces []string
	deps.Context.SetPromptTurnSurface = func(_ string, id string) { surfaces = append(surfaces, id) }
	deps.Context.OrchestrateCounts = deps.Context.ImplementSessionState
	deps.Closeout.RejectFmt = formatter
	var results []*api.ToolResult
	deps.Projection.AppendMessages = func(_ context.Context, _ string, msgs ...api.Message) error {
		for _, msg := range msgs {
			if res := msg.ToolResult; res != nil && res.ToolCallID == call.ID {
				if len(surfaces) == 0 || surfaces[0] != initial.TurnProfile.SurfaceID || surfaces[len(surfaces)-1] != st.TurnProfile.SurfaceID {
					t.Errorf("%s: preliminary and assembled surfaces %v, want %s then %s", st.ID, surfaces, initial.TurnProfile.SurfaceID, st.TurnProfile.SurfaceID)
				}
				results = append(results, res)
			}
		}
		return nil
	}
	deps.Tools.BeforeToolRun = func(_ context.Context, _ *api.Session, _ []api.Message, tool string, _ map[string]any) (string, bool, error) {
		t.Errorf("%s: denied call reached execution hook for %s", st.ID, tool)
		return "", true, nil
	}
	loop := promptloop.NewPromptLoop(deps)
	_, err := loop.Run(t.Context(), promptloop.PromptRunInput{
		SessionID: sess.ID, Session: sess, History: slices.Clone(st.History), ProfileID: sess.AgentType, Machine: frame.Machine,
		ToolCtx: tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: sess.AgentType}},
	})
	contractcheck.FailErr(t, "Run "+st.ID, err)
	if len(model.requests) == 0 {
		t.Fatalf("%s: no model request", st.ID)
	}
	first := model.requests[0]
	if first.Debug.Surface != st.TurnProfile.SurfaceID || slices.ContainsFunc(first.Tools, func(meta tools.ToolMeta) bool { return meta.Name == call.Name }) {
		t.Fatalf("%s: expected %s without write, got %s", st.ID, st.TurnProfile.SurfaceID, first.Debug.Surface)
	}
	if len(results) != 1 {
		t.Fatalf("%s: got %d settlements for one write", st.ID, len(results))
	}
	orchestrating := surfacecatalog.ExecutionMode(st.TurnProfile.SurfaceID) == surfacecatalog.ExecutionModeOrchestrate
	wantCode := "TOOL_NOT_OFFERED"
	if orchestrating {
		wantCode = "COORDINATOR_ORCHESTRATE_WRITE_DENIED"
	}
	if results[0].Outcome != api.ToolResultOutcomeRejected || results[0].Invocation != nil || len(results[0].Feedback) == 0 || results[0].Feedback[0].Code != wantCode {
		t.Fatalf("%s: write outcome=%s codes=%v feedback=%+v invocation=%v", st.ID, results[0].Outcome, results[0].Codes, results[0].Feedback, results[0].Invocation)
	}
	data := results[0].Feedback[0].Details
	if data["turn_surface"] != first.Debug.Surface {
		t.Fatalf("%s: feedback surface %v, model saw %s", st.ID, data["turn_surface"], first.Debug.Surface)
	}
	if !orchestrating {
		return
	}
	if data["workers_in_flight"] != st.ImplementState.WorkersInFlight || data["results_pending"] != surface.ResultsPending(st.ImplementState) || data["direct_work_returns"] != st.DirectWorkReturns {
		t.Fatalf("%s: delivered facts %+v, want running=%d pending=%d return=%t", st.ID, data, st.ImplementState.WorkersInFlight, surface.ResultsPending(st.ImplementState), st.DirectWorkReturns)
	}
}
