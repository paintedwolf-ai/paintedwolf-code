package contract

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
)

// orchestrationTools are the lifecycle tools a surface that runs workers keeps.
var orchestrationTools = []string{"answer_decision", "update_progress", "worker_cancel", "wait"}

// surfaceRow is what one coordinator surface's immediate tools must hold and
// must not.
type surfaceRow struct {
	ID                string
	Requires, Forbids []string
}

var surfaces = []surfaceRow{
	{
		ID: "implement_routing",
		// command orients at the repository root; scan_query reads the host
		// scan on project open; promote_overlay settles pending overlays.
		Requires: []string{"command", "scan_query", "promote_overlay", "task"},
		Forbids:  []string{"read", "delegate_dispatch"},
	},
	{
		ID:       "implement_dispatch",
		Requires: append([]string{"command", "command_output", "command_stop", "task", "promote_overlay", "reject_overlay", "ask_user"}, orchestrationTools...),
		Forbids:  []string{"read", "grep", "pack_board", "list_dir", "delegate_dispatch"},
	},
	{
		ID: "implement_overlay_promote",
		// Integration runs through promote_overlay and reject_overlay, or
		// task for partial legs, never a direct edit.
		Requires: append([]string{"promote_overlay", "reject_overlay", "preview_overlay", "task", "ask_user", "command"}, orchestrationTools...),
		Forbids:  []string{"edit", "replace_lines", "delegate_dispatch"},
	},
	{
		ID: "implement_overlay_review",
		// Review delivered results while sibling workers stay in flight:
		// read-only command + overlay adjudication, no request_tools.
		Requires: append([]string{"promote_overlay", "reject_overlay", "preview_overlay", "task", "ask_user", "command", "command_output", "command_stop"}, orchestrationTools...),
		Forbids:  []string{"edit", "replace_lines", "delegate_dispatch", "request_tools"},
	},
	{
		ID: "implement_synthesis",
		// Wrap-up is read-only and reports; it reconciles the checklist.
		Requires: []string{"command", "scan_pack", "scan_query", "render_view", "update_progress"},
		Forbids:  []string{"task", "write", "edit", "wait", "pack_board", "worker_cancel", "answer_decision", "promote_overlay", "reject_overlay", "preview_overlay"},
	},
	{
		ID: "implement_park",
		// The wait loop re-enters on every worker event, so the park floor
		// stays closed except for reading: nothing loadable, no request_tools.
		Requires: append([]string{"command", "command_output", "command_stop", "task", "pack_board"}, orchestrationTools...),
		Forbids:  []string{"read", "grep", "promote_overlay", "delegate_dispatch", "request_tools"},
	},
	{
		ID: "implement_investigate",
		// Worker dispatch and page capture stay deferred.
		Requires: []string{"command", "skills_read", "request_tools", "ask_user"},
		Forbids:  []string{"write", "read", "grep", "list_dir", "git_status", "task", "capture_page"},
	},
	{ID: "await_user", Requires: []string{"ask_user", "wait", "workflow_advance"}, Forbids: []string{"write", "edit", "replace_lines"}},
	{ID: "recon_reconcile", Requires: []string{"workflow_transition"}, Forbids: []string{"task", "fanout_plan", "workflow_advance"}},
	{ID: "workflow_compose", Requires: []string{"workflow_compose", "workflow_persist", "state_start"}},
	{ID: "plan_stub"},
	{ID: "plan_research"},
	{ID: "plan_approve"},
	{ID: "plan_execute"},
}

func immediateTools(t *testing.T, id string) []string {
	t.Helper()
	plan, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: id}, 1)
	if err != nil {
		t.Fatalf("compile the %s tool plan: %v", id, err)
	}
	return plan.ImmediateNames()
}

func TestCoordinatorSurfaceTools(t *testing.T) {
	for _, row := range surfaces {
		t.Run(row.ID, func(t *testing.T) {
			tools := immediateTools(t, row.ID)
			if len(tools) == 0 {
				t.Error("surface has no tools")
			}
			for _, tool := range row.Requires {
				if !slices.Contains(tools, tool) {
					t.Errorf("missing %s", tool)
				}
			}
			for _, tool := range row.Forbids {
				if slices.Contains(tools, tool) {
					t.Errorf("unexpected %s", tool)
				}
			}
		})
	}
}

func TestSynthesisIsNotARoutingSuperset(t *testing.T) {
	synthesis := immediateTools(t, "implement_synthesis")
	for _, tool := range immediateTools(t, "implement_routing") {
		if !slices.Contains(synthesis, tool) {
			return
		}
	}
	t.Error("implement_synthesis carries every implement_routing tool")
}
