package hoststate_test

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

// TestBR09ProductionRefusalProducerMatchesHostStateDirectWorkReturns fulfills
// Decision 007 (007-br10-render-inputs.md): compares the actual BR09 production
// write-denial emitter (native.ProgramWriteScopeReject driven by Turn fields
// computed from surface.DirectWorkReturns and surface.ResultsPending) against
// hoststate.CoordinatorState.DirectWorkReturns across every orchestrate-family
// coordinator state, distinguishing states enumerated from refusals delivered.
func TestBR09ProductionRefusalProducerMatchesHostStateDirectWorkReturns(t *testing.T) {
	states, err := hoststate.CoordinatorStates(t.Context())
	contractcheck.FailErr(t, "CoordinatorStates", err)
	table, err := surface.ShippedCoordinatorFlowTable()
	contractcheck.FailErr(t, "ShippedCoordinatorFlowTable", err)

	scopeErr := &sandbox.ScopeError{
		Kind:    sandbox.ScopeWrite,
		Profile: toolcontract.CoordinatorProfileID,
		Path:    "src/main.go",
	}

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

		sess := &api.Session{Mode: st.SessionMode, Posture: st.Posture}
		prodDWR := surface.DirectWorkReturns(table, st.RunContext, st.History, st.ImplementState, sess)
		prodPending := surface.ResultsPending(st.ImplementState)
		tctx := tools.ToolContext{
			Identity: tools.InvocationIdentity{Agent: toolcontract.CoordinatorProfileID},
			Turn: tools.InvocationTurn{
				TurnSurfaceID:     st.TurnProfile.SurfaceID,
				WorkersInFlight:   st.ImplementState.WorkersInFlight,
				ResultsPending:    prodPending,
				DirectWorkReturns: prodDWR,
			},
		}

		err := native.ProgramWriteScopeReject(t.Context(), nil, tctx, toolcontract.CoordinatorProfileID, "mkdir", scopeErr)
		var tr *toolrejection.ToolReject
		if !errors.As(err, &tr) {
			t.Fatalf("%s: production producer returned %T (%v), want *toolrejection.ToolReject", st.ID, err, err)
		}
		if tr.Code != "COORDINATOR_ORCHESTRATE_WRITE_DENIED" {
			t.Fatalf("%s: code = %q, want COORDINATOR_ORCHESTRATE_WRITE_DENIED", st.ID, tr.Code)
		}
		if tr.Data["direct_work_returns"] != st.DirectWorkReturns {
			t.Fatalf("%s: emitted direct_work_returns = %v, hoststate DirectWorkReturns = %v",
				st.ID, tr.Data["direct_work_returns"], st.DirectWorkReturns)
		}
		if tr.Data["workers_in_flight"] != st.ImplementState.WorkersInFlight {
			t.Fatalf("%s: emitted workers_in_flight = %v, want %d",
				st.ID, tr.Data["workers_in_flight"], st.ImplementState.WorkersInFlight)
		}
		if tr.Data["results_pending"] != prodPending {
			t.Fatalf("%s: emitted results_pending = %v, want %d",
				st.ID, tr.Data["results_pending"], prodPending)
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
	t.Logf("BR09 production refusal parity: enumerated=%d delivered=%d dwr=%v surfaces=%v",
		enumerated, delivered, seenDWR, seenSurface)
}
