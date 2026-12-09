package surface

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Execution mode and the turn template follow each surface's declared
// properties; a phase-bound template comes first and a surface without a
// template takes the session posture's.
func TestSurfaceModeAndTemplateFollowCatalog(t *testing.T) {
	catalog, err := surfacecatalog.Load()
	testutil.FailErr(t, "load catalog", err)
	postures := []api.SessionPosture{api.SessionPostureSpec, api.SessionPostureVet, api.SessionPostureOrchestrate, api.SessionPostureBuild}
	for _, id := range catalog.SurfaceIDs() {
		row, err := catalog.Surface(id)
		testutil.FailErr(t, "surface "+id, err)
		if got := surfacecatalog.ExecutionMode(id); got != row.ExecutionMode {
			t.Errorf("surfacecatalog.ExecutionMode(%s) = %q, catalog declares %q", id, got, row.ExecutionMode)
		}
		for _, posture := range postures {
			want := row.Template
			if want == "" {
				want = postureSurfaceTemplate(posture)
			}
			if got := resolveSurfaceTemplate(id, api.CoordinatorRunContext{}, posture); got != want {
				t.Errorf("resolveSurfaceTemplate(%s, %s) = %q, want %q", id, posture, got, want)
			}
			bound := api.CoordinatorRunContext{PhaseCoordinatorSurface: id, PhaseSurfaceTemplate: "phase-bound.md"}
			if got := resolveSurfaceTemplate(id, bound, posture); got != "phase-bound.md" {
				t.Errorf("resolveSurfaceTemplate(%s) with a phase-bound template = %q", id, got)
			}
		}
	}
}
