package contract

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// toolExpectation names tools a surface must and must not offer at once.
type toolExpectation struct{ requires, forbids []string }

// surfaceTools holds what is particular to one surface. Acts on workers, plans
// and phases are rows that a command writes, so every surface needs command.
var surfaceTools = map[string]toolExpectation{
	"implement_routing": {
		requires: []string{"command"},
	},
	"implement_dispatch": {
		requires: []string{"command"},
	},
	"implement_overlay_promote": {
		requires: []string{"command"},
	},
	"implement_overlay_review": {
		// Sibling workers are still running, so nothing more loads here.
		requires: []string{"command"},
		forbids:  []string{"request_tools"},
	},
	"implement_synthesis": {
		requires: []string{"command", "render_view"},
	},
	"implement_park": {
		// Every worker event re-enters this surface, so it stays closed.
		requires: []string{"command"},
		forbids:  []string{"request_tools"},
	},
	"implement_investigate": {
		requires: []string{"command", "skills_read", "request_tools"},
		forbids:  []string{"capture_page"},
	},
	"orchestrate_plan":    {requires: []string{"command"}},
	"recon_reconcile":     {requires: []string{"command"}},
	"workflow_compose":    {requires: []string{"command"}},
	"plan_stub":           {requires: []string{"command"}},
	"plan_research":       {requires: []string{"command"}},
	"plan_approve":        {requires: []string{"command"}},
	"plan_execute":        {requires: []string{"command"}},
	"plan_review":         {requires: []string{"command"}},
	"survey_execute":      {requires: []string{"command"}},
	"review_adjudicate":   {requires: []string{"command"}},
	"decision_adjudicate": {requires: []string{"command"}},
	"await_user":          {requires: []string{"command"}},
	// The host moves the phase on.
	"await_host":          {requires: []string{"command"}},
	"observe_investigate": {requires: []string{"command", "skills_read", "request_tools"}, forbids: []string{"terminal_open", "restore_version"}},
	"observe_plan":        {requires: []string{"command"}},
	"observe_synthesis":   {requires: []string{"command"}, forbids: []string{"render_view"}},
}

func TestCoordinatorSurfaceTools(t *testing.T) {
	catalog, err := surfacecatalog.Load()
	contractcheck.FailErr(t, "load the surface catalog", err)
	declared := catalog.SurfaceIDs()
	for id := range surfaceTools {
		if !slices.Contains(declared, id) {
			t.Errorf("%s is not a declared surface", id)
		}
	}
	for _, id := range declared {
		t.Run(id, func(t *testing.T) {
			want, ok := surfaceTools[id]
			if !ok {
				t.Fatal("surface has no expected tools")
			}
			plan, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: id}, 1)
			contractcheck.FailErr(t, "compile the tool plan", err)
			tools := plan.ImmediateNames()
			for _, tool := range want.requires {
				if !slices.Contains(tools, tool) {
					t.Errorf("missing %s", tool)
				}
			}
			for _, tool := range want.forbids {
				if slices.Contains(tools, tool) {
					t.Errorf("unexpected %s", tool)
				}
			}
		})
	}
}
