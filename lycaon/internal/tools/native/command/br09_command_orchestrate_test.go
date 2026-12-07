package command

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestBR09CommandRedirectAndEffectMapping(t *testing.T) {
	orchestrateSurfaces := []string{
		"implement_routing",
		surface.SurfaceImplementDispatch,
		surface.SurfaceImplementPark,
		surface.SurfaceImplementOverlayReview,
		surface.SurfaceImplementOverlayPromote,
	}
	scopeErr := &sandbox.ScopeError{
		Kind:    sandbox.ScopeWrite,
		Profile: coordinatorProfileID,
		Path:    "out.txt",
	}

	for _, surf := range orchestrateSurfaces {
		for _, dwr := range []bool{false, true} {
			tctx := tools.ToolContext{
				Identity: tools.InvocationIdentity{Agent: coordinatorProfileID},
				Turn: tools.InvocationTurn{
					TurnSurfaceID:     surf,
					WorkersInFlight:   1,
					ResultsPending:    1,
					DirectWorkReturns: dwr,
				},
			}

			// Redirect write scope refusal -> COORDINATOR_ORCHESTRATE_WRITE_DENIED.
			err := redirectWriteScopeReject(t.Context(), nil, tctx, "out.txt", coordinatorProfileID, "command", scopeErr)
			var tr *toolrejection.ToolReject
			if !errors.As(err, &tr) || tr.Code != "COORDINATOR_ORCHESTRATE_WRITE_DENIED" {
				t.Fatalf("redirectWriteScopeReject(%s) = %v, want COORDINATOR_ORCHESTRATE_WRITE_DENIED", surf, err)
			}
			if tr.Data["workers_in_flight"] != 1 || tr.Data["results_pending"] != 1 || tr.Data["direct_work_returns"] != dwr {
				t.Fatalf("redirectWriteScopeReject(%s) data = %+v", surf, tr.Data)
			}

			// Refused command effect class -> COORDINATOR_ORCHESTRATE_WRITE_DENIED.
			effRej := &toolrejection.ToolReject{
				Code: "COMMAND_EFFECT_NOT_ALLOWED",
				Data: map[string]any{"command": "mkdir", "class": "mutation"},
			}
			mapped := mapOrchestrateCommandEffectReject(tctx, effRej)
			if mapped == nil || mapped.Code != "COORDINATOR_ORCHESTRATE_WRITE_DENIED" {
				t.Fatalf("mapOrchestrateCommandEffectReject(%s) = %+v, want COORDINATOR_ORCHESTRATE_WRITE_DENIED", surf, mapped)
			}
			if mapped.Data["workers_in_flight"] != 1 || mapped.Data["results_pending"] != 1 || mapped.Data["direct_work_returns"] != dwr || mapped.Data["turn_surface"] != surf {
				t.Fatalf("mapOrchestrateCommandEffectReject(%s) data = %+v", surf, mapped.Data)
			}
		}
	}

	// Non-orchestrate surface (observe_investigate) keeps COMMAND_EFFECT_NOT_ALLOWED.
	obsCtx := tools.ToolContext{
		Identity: tools.InvocationIdentity{Agent: coordinatorProfileID},
		Turn:     tools.InvocationTurn{TurnSurfaceID: "observe_investigate"},
	}
	if mapped := mapOrchestrateCommandEffectReject(obsCtx, &toolrejection.ToolReject{Code: "COMMAND_EFFECT_NOT_ALLOWED"}); mapped != nil {
		t.Fatalf("observe_investigate should not map to COORDINATOR_ORCHESTRATE_WRITE_DENIED, got %+v", mapped)
	}
}
