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

// surfaceTools holds what is particular to one surface. What a declared exit
// or a worker dispatch implies is checked for every surface below.
var surfaceTools = map[string]toolExpectation{
	"implement_routing": {
		// The host scan is ready when the project opens.
		requires: []string{"command", "scan_query", "promote_overlay", "task"},
	},
	"implement_dispatch": {
		requires: []string{"command", "command_output", "task", "promote_overlay", "reject_overlay", "ask_user"},
		forbids:  []string{"pack_board"},
	},
	"implement_overlay_promote": {
		requires: []string{"command", "promote_overlay", "reject_overlay", "preview_overlay", "task", "ask_user"},
	},
	"implement_overlay_review": {
		// Sibling workers are still running, so nothing more loads here.
		requires: []string{"command", "command_output", "promote_overlay", "reject_overlay", "preview_overlay", "task", "ask_user"},
		forbids:  []string{"request_tools"},
	},
	"implement_synthesis": {
		requires: []string{"command", "scan_pack", "scan_query", "render_view", "update_progress"},
		forbids:  []string{"pack_board", "worker_cancel", "answer_decision", "promote_overlay", "reject_overlay", "preview_overlay"},
	},
	"implement_park": {
		// Every worker event re-enters this surface, so it stays closed.
		requires: []string{"command", "command_output", "task", "pack_board"},
		forbids:  []string{"promote_overlay", "request_tools"},
	},
	"implement_investigate": {
		requires: []string{"command", "skills_read", "request_tools", "ask_user", "task"},
		forbids:  []string{"capture_page"},
	},
	"orchestrate_plan":    {requires: []string{"fanout_plan", "workflow_advance", "ask_user"}, forbids: []string{"task"}},
	"recon_reconcile":     {requires: []string{"workflow_transition"}, forbids: []string{"task", "fanout_plan", "workflow_advance"}},
	"workflow_compose":    {requires: []string{"workflow_compose", "workflow_persist", "state_start"}, forbids: []string{"task"}},
	"plan_stub":           {requires: []string{"ask_user", "update_progress"}, forbids: []string{"task", "workflow_advance"}},
	"plan_research":       {requires: []string{"task", "workflow_advance"}},
	"plan_approve":        {requires: []string{"workflow_transition"}, forbids: []string{"task"}},
	"plan_execute":        {requires: []string{"plan_from_blueprint", "task"}},
	"plan_review":         {requires: []string{"read_review", "task"}},
	"survey_execute":      {requires: []string{"task", "pack_board"}, forbids: []string{"workflow_advance"}},
	"review_adjudicate":   {requires: []string{"read_review", "task"}},
	"decision_adjudicate": {requires: []string{"read_review", "task"}},
	"await_user":          {requires: []string{"ask_user", "wait", "workflow_advance"}},
	// The host moves the phase on.
	"await_host":          {requires: []string{"worker_history", "ask_user"}, forbids: []string{"task", "workflow_advance", "workflow_transition"}},
	"observe_investigate": {requires: []string{"command", "skills_read", "request_tools", "ask_user"}, forbids: []string{"terminal_open", "restore_version"}},
	"observe_plan":        {requires: []string{"fanout_plan", "workflow_advance", "ask_user"}, forbids: []string{"task"}},
	"observe_synthesis":   {requires: []string{"command", "read_findings", "update_progress"}, forbids: []string{"worker_cancel", "answer_decision", "render_view"}},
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
			row, err := catalog.Surface(id)
			contractcheck.FailErr(t, "read the surface", err)
			plan, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: id}, 1)
			contractcheck.FailErr(t, "compile the tool plan", err)
			tools := plan.ImmediateNames()
			if row.Exit == surfacecatalog.ExitReport && !slices.Contains(want.requires, "task") {
				want.forbids = append(slices.Clone(want.forbids), "task")
			}
			if row.Exit == surfacecatalog.ExitVerdict {
				want.requires = append(slices.Clone(want.requires), "submit_verdict", "ask_user")
			}
			if slices.Contains(tools, "task") {
				want.requires = append(slices.Clone(want.requires), "answer_decision", "worker_cancel", "wait")
			}
			// A command can leave a job running.
			if slices.Contains(tools, "command") {
				want.requires = append(slices.Clone(want.requires), "command_output", "wait")
			}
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
