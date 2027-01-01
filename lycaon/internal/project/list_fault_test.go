package project_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A stored project that cannot be opened hides no other project, and its folder
// still counts as attached.
func TestListKeepsProjectsBesideOneThatCannotBeOpened(t *testing.T) {
	store := testdbfixture.Open(t, "project.db")
	registry := project.NewSQLRegistry(store)
	folders := map[string]string{"healthy": t.TempDir(), "broken": t.TempDir()}
	for id, dir := range folders {
		testdbseed.InsertProjectRootWithID(t, store, id, id+"-root", dir)
	}
	_, err := store.ExecContext(t.Context(), `UPDATE project_roots SET label = 'scratch' WHERE id = 'broken-root'`)
	testutil.FailErr(t, "store a label of the host", err)

	projects, err := registry.List(t.Context())
	testutil.FailErr(t, "list projects", err)
	faults := map[string]bool{}
	for _, p := range projects {
		faults[p.ID] = p.Fault != ""
	}
	if len(faults) != 2 || faults["healthy"] || !faults["broken"] {
		t.Errorf("faults by project: %v", faults)
	}
	if !project.HasPath(projects, folders["broken"]) {
		t.Error("the folder of the project that cannot be opened counts as detached")
	}
	if _, err := registry.Get(t.Context(), "broken"); err == nil {
		t.Error("the project opens without its fault")
	}
}
