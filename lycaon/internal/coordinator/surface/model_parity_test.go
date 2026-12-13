package surface

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A session's route never changes the tools its coordinator surface offers.
func TestEveryProviderKindCompilesTheSameToolPlan(t *testing.T) {
	catalog, err := surfacecatalog.Load()
	testutil.FailErr(t, "load surface catalog", err)
	kinds := shippedProviderKinds(t)
	for _, surfaceID := range catalog.SurfaceIDs() {
		for _, mode := range api.AllSessionModeValues() {
			unrouted := compiledSurfaceTools(t, surfaceID, &api.Session{Mode: mode})
			for _, kind := range kinds {
				routed := compiledSurfaceTools(t, surfaceID, &api.Session{Mode: mode, ProviderID: kind, Model: kind + "-model"})
				if !slices.Equal(routed.immediate, unrouted.immediate) || !slices.Equal(routed.deferred, unrouted.deferred) {
					t.Errorf("surface %s, mode %s, provider kind %s: plan %+v, unrouted %+v", surfaceID, mode, kind, routed, unrouted)
				}
			}
		}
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

// shippedProviderKinds lists the provider kinds the shipped catalog offers.
func shippedProviderKinds(t *testing.T) []string {
	t.Helper()
	catalog, err := llm.NewProviderCatalogAt(filepath.Join(t.TempDir(), "providers.local.yaml"))
	testutil.FailErr(t, "load provider catalog", err)
	var kinds []string
	for _, template := range catalog.KindTemplates() {
		kinds = append(kinds, template.Kind)
	}
	if len(kinds) == 0 {
		t.Fatal("shipped provider catalog offers no kinds")
	}
	return kinds
}
