package projectroot_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
)

func TestHistoryRetiredVariablesDetachRenameAndMove(t *testing.T) {
	var h projectroot.History
	const projectID = "proj-fp02"

	app1 := projectroot.RootRef{ID: "r1", Label: "my.app", Variable: "my_app", Path: "/abs/my.app", IsPrimary: true}
	app2 := projectroot.RootRef{ID: "r2", Label: "my-app", Variable: "my_app_2", Path: "/abs/my-app"}

	// Path-only move under the same ID and label must NOT retire the variable.
	app1Moved := app1
	app1Moved.Path = "/abs/moved-my.app"
	change, changed := h.Record(projectID, []projectroot.RootRef{app1, app2}, []projectroot.RootRef{app1Moved, app2})
	if !changed {
		t.Fatal("expected move to be recorded")
	}
	if change.ModelVisible() {
		t.Fatal("path-only move must not be model-visible")
	}
	if retired := h.RetiredVariables(projectID); len(retired) != 0 {
		t.Fatalf("path-only move retired variables: %v", retired)
	}
	view := h.View(projectID)
	if _, stale := view.StaleVariable([]projectroot.RootRef{app1Moved, app2}, "my_app"); stale {
		t.Fatal("path-only move must not mark variable stale")
	}
	if r, stale := view.StalePath([]projectroot.RootRef{app1Moved, app2}, "/abs/my.app/config.json"); !stale || r.Reason != projectroot.RootMoved {
		t.Fatalf("expected stale path after move, got %+v, %v", r, stale)
	}

	// Detaching my.app retires $my_app and leaves $my_app_2 active.
	change, changed = h.Record(projectID, []projectroot.RootRef{app1Moved, app2}, []projectroot.RootRef{app2})
	if !changed || !change.ModelVisible() {
		t.Fatalf("expected model-visible detach change, got %+v, %v", change, changed)
	}
	retired := h.RetiredVariables(projectID)
	if _, ok := retired["my_app"]; !ok {
		t.Fatalf("expected my_app in RetiredVariables, got %v", retired)
	}
	view = h.View(projectID)
	if r, stale := view.StaleVariable([]projectroot.RootRef{app2}, "my_app"); !stale || r.Reason != projectroot.RootDetached || r.Root.Label != "my.app" {
		t.Fatalf("StaleVariable(my_app) = %+v, %v", r, stale)
	}
	if _, stale := view.StaleVariable([]projectroot.RootRef{app2}, "my_app_2"); stale {
		t.Fatal("active variable my_app_2 must not be stale")
	}

	// Renaming my-app -> service retires $my_app_2 and populates RootRename variables.
	app2Renamed := app2
	app2Renamed.Label = "service"
	app2Renamed.Variable = "service"
	change, changed = h.Record(projectID, []projectroot.RootRef{app2}, []projectroot.RootRef{app2Renamed})
	if !changed || len(change.Renamed) != 1 {
		t.Fatalf("expected rename change, got %+v", change)
	}
	if change.Renamed[0].OldVariable != "my_app_2" || change.Renamed[0].NewVariable != "service" {
		t.Fatalf("RootRename variables = %+v", change.Renamed[0])
	}
	retired = h.RetiredVariables(projectID)
	if _, ok := retired["my_app_2"]; !ok {
		t.Fatalf("expected my_app_2 in RetiredVariables, got %v", retired)
	}
	view = h.View(projectID)
	if r, stale := view.StaleVariable([]projectroot.RootRef{app2Renamed}, "my_app_2"); !stale || r.Reason != projectroot.RootRenamed || r.Successor.Variable != "service" {
		t.Fatalf("StaleVariable(my_app_2) = %+v, %v", r, stale)
	}

	// After a restart (fresh empty History), retired sets are empty.
	var restarted projectroot.History
	if got := restarted.RetiredVariables(projectID); len(got) != 0 {
		t.Fatalf("fresh history must have no retired variables, got %v", got)
	}
	if _, stale := restarted.View(projectID).StaleVariable([]projectroot.RootRef{app2Renamed}, "my_app"); stale {
		t.Fatal("fresh history must not report stale variable")
	}
}
