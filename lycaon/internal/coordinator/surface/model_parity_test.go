package surface

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/llm/providerkind"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A session's route never changes the tools its coordinator surface offers.
func TestEveryProviderKindCompilesTheSameToolPlan(t *testing.T) {
	kinds, err := providerkind.Load()
	testutil.FailErr(t, "load provider kinds", err)
	catalog, err := surfacecatalog.Load()
	testutil.FailErr(t, "load surface catalog", err)
	surfaces, modes, providers := catalog.SurfaceIDs(), api.AllSessionModeValues(), kinds.Names()
	if len(surfaces) == 0 || len(modes) == 0 || len(providers) == 0 {
		t.Fatalf("provider parity requires surfaces, session modes and providers, got %d, %d, %d", len(surfaces), len(modes), len(providers))
	}
	offered := make(map[api.SessionMode]bool)
	for _, surfaceID := range surfaces {
		for _, mode := range modes {
			unrouted := compiledSurfaceTools(t, surfaceID, &api.Session{Mode: mode})
			if len(unrouted.immediate)+len(unrouted.deferred) != 0 {
				offered[mode] = true
			}
			for _, kind := range providers {
				routed := compiledSurfaceTools(t, surfaceID, &api.Session{Mode: mode, ProviderID: kind, Model: kind + "-model"})
				if !slices.Equal(routed.immediate, unrouted.immediate) || !slices.Equal(routed.deferred, unrouted.deferred) {
					t.Errorf("surface %s, mode %s, provider kind %s: plan %+v, unrouted %+v", surfaceID, mode, kind, routed, unrouted)
				}
			}
		}
	}
	// Agent investigation and read-only Ask both have live tool surfaces.
	// Other modes and individual surfaces can intentionally offer no tools.
	if !offered[api.SessionModeAgent] || !offered[api.SessionModeAsk] {
		t.Fatalf("provider comparisons omitted live agent or ask plans: %v", offered)
	}
}

type surfaceTools struct{ immediate, deferred []string }

func compiledSurfaceTools(t *testing.T, surfaceID string, sess *api.Session) surfaceTools {
	t.Helper()
	profile := ResolveTurnProfileForSurface(surfaceID, api.CoordinatorRunContext{}, sess)
	plan, err := CompileToolPlan(profile, 1)
	testutil.FailErr(t, "compile "+surfaceID, err)
	return surfaceTools{immediate: plan.ImmediateNames(), deferred: plan.DeferredNames()}
}
