package hoststate_test

import (
	"context"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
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
		if surface.ExecutionModeFamily(st.TurnProfile.SurfaceID) != surface.ExecutionModeFamilyOrchestrate {
			continue
		}
		enumerated++

		checkDeniedWrite(t, st, rejectFmt)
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

func checkDeniedWrite(t *testing.T, st hoststate.CoordinatorState, formatter *guidance.StaticRejectFormatter) {
	t.Helper()
	call := api.ToolCall{ID: "c-write", Name: "write", Args: map[string]any{"path": "src/main.go", "content": "x"}}
	model := &recordingLLMClient{firstCalls: []api.ToolCall{call}}
	deps, sess, frame := coordinatorSeam(t, st, model)
	deps.Context.OrchestrateCounts = deps.Context.ImplementSessionState
	deps.Closeout.RejectFmt = formatter
	var results []*api.ToolResult
	deps.Projection.AppendMessages = func(_ context.Context, _ string, msgs ...api.Message) error {
		for _, msg := range msgs {
			if res := msg.ToolResult; res != nil && res.ToolCallID == call.ID {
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
	if results[0].Outcome != api.ToolResultOutcomeRejected || results[0].Invocation != nil || len(results[0].Feedback) == 0 || results[0].Feedback[0].Code != "COORDINATOR_ORCHESTRATE_WRITE_DENIED" {
		t.Fatalf("%s: write outcome=%s codes=%v feedback=%+v invocation=%v", st.ID, results[0].Outcome, results[0].Codes, results[0].Feedback, results[0].Invocation)
	}
	data := results[0].Feedback[0].Details
	if data["workers_in_flight"] != st.ImplementState.WorkersInFlight || data["results_pending"] != surface.ResultsPending(st.ImplementState) || data["direct_work_returns"] != st.DirectWorkReturns {
		t.Fatalf("%s: delivered facts %+v, want running=%d pending=%d return=%t", st.ID, data, st.ImplementState.WorkersInFlight, surface.ResultsPending(st.ImplementState), st.DirectWorkReturns)
	}
}
