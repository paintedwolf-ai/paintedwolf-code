package hoststate_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

// TestBR09ProductionRefusalProducerMatchesHostStateDirectWorkReturns fulfills
// Decision 007 (007-br10-render-inputs.md): dispatches a real refused write tool
// call through promptloop's production batch path (with OrchestrateCounts wired
// to each hoststate.CoordinatorState's ImplementState and RunContext) and verifies
// that the delivered COORDINATOR_ORCHESTRATE_WRITE_DENIED refusal carries the
// exact workers_in_flight, results_pending, and direct_work_returns matching
// hoststate.CoordinatorState.DirectWorkReturns.
func TestBR09ProductionRefusalProducerMatchesHostStateDirectWorkReturns(t *testing.T) {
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

		sess := &api.Session{
			ID:        "sess-" + st.ID,
			AgentType: toolcontract.CoordinatorProfileID,
			Mode:      st.SessionMode,
			Posture:   st.Posture,
		}
		implState := st.ImplementState
		wantPending := surface.ResultsPending(implState)

		loop := promptloop.NewPromptLoop(promptloop.PromptLoopDeps{
			Context: promptloop.ContextDeps{
				OrchestrateCounts: func(context.Context, *api.Session) surface.ImplementSessionState {
					return implState
				},
			},
			Projection: promptloop.ProjectionDeps{
				AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
			},
			Closeout: promptloop.CloseoutDeps{
				RejectFmt: rejectFmt,
			},
		})
		res, runErr := loop.ExecuteBatchForContract(
			t.Context(),
			sess,
			st.RunContext,
			st.History,
			st.TurnProfile.SurfaceID,
			promptloop.ContractTurn{Plan: st.Plan},
			[]api.ToolCall{{ID: "c-write", Name: "write", Args: map[string]any{"path": "src/main.go", "content": "x"}}},
		)
		contractcheck.FailErr(t, "ExecuteBatchForContract "+st.ID, runErr)

		var body string
		for _, msg := range res {
			if msg.ToolResult != nil && msg.ToolResult.ToolCallID == "c-write" {
				body = msg.Content
				break
			}
		}
		if body == "" {
			t.Fatalf("%s: no tool result delivered for refused write call", st.ID)
		}
		if !strings.Contains(body, "Code: COORDINATOR_ORCHESTRATE_WRITE_DENIED") {
			t.Fatalf("%s: delivered refusal missing COORDINATOR_ORCHESTRATE_WRITE_DENIED:\n%s", st.ID, body)
		}
		wantCounts := fmt.Sprintf("%d worker(s) running, %d result(s)", implState.WorkersInFlight, wantPending)
		if !strings.Contains(body, wantCounts) {
			t.Fatalf("%s: delivered refusal missing %q:\n%s", st.ID, wantCounts, body)
		}
		if st.DirectWorkReturns {
			if !strings.Contains(body, "You work directly again when no worker is running and no result is waiting.") {
				t.Fatalf("%s: DirectWorkReturns=true but refusal omitted return clause:\n%s", st.ID, body)
			}
		} else {
			if strings.Contains(body, "You work directly again") {
				t.Fatalf("%s: DirectWorkReturns=false but refusal promised direct work returns:\n%s", st.ID, body)
			}
		}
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

var _ = inject.CoordinatorTurnFrame{}
var _ = tools.ToolContext{}
