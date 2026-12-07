package promptloop

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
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
