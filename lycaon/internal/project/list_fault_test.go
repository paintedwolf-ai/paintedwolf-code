package project_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A stored project that cannot be opened hides no other project, its folder
// still counts as attached, and the project or only its folder can be removed.
func TestListKeepsProjectsBesideOneThatCannotBeOpened(t *testing.T) {
	heals := map[string]bool{"host label": true, "folder's date": true, "promotion's date": true}
	for name, damage := range map[string]string{
		"host label":       `UPDATE project_roots SET label = 'scratch' WHERE id = 'broken-root'`,
		"creation date":    `UPDATE projects SET created_at = 'never' WHERE id = 'broken'`,
		"last opened":      `UPDATE projects SET last_opened_at = 'never' WHERE id = 'broken'`,
		"cover date":       `UPDATE projects SET cover_updated_at = 'never' WHERE id = 'broken'`,
		"trust":            `UPDATE projects SET trust_enabled = '[1]' WHERE id = 'broken'`,
		"trust baseline":   `UPDATE projects SET trust_read_baseline = '[1]' WHERE id = 'broken'`,
		"folder's date":    `UPDATE project_roots SET added_at = 'never' WHERE id = 'broken-root'`,
		"promotion's date": `INSERT INTO project_promotions(project_id, root_id, source_path, destination_path, stage_path, reservation_path, phase, created_at, updated_at) VALUES ('broken', 'broken-root', '/a', '/b', '/c', '/d', 'queued', 'never', 'never')`,
	} {
		t.Run(name, func(t *testing.T) {
			store := testdbfixture.Open(t, "project.db")
			registry := project.NewSQLRegistry(store)
			folders := map[string]string{"healthy": t.TempDir(), "broken": t.TempDir()}
			for id, dir := range folders {
				testdbseed.InsertProjectRootWithID(t, store, id, id+"-root", dir)
			}
			_, err := store.ExecContext(t.Context(), damage)
			testutil.FailErr(t, "damage the stored project", err)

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
			leaving, err := registry.GetForRemoval(t.Context(), "broken")
			testutil.FailErr(t, "load the project for its removal", err)
			if leaving.Fault == "" || len(leaving.Roots) != 1 {
				t.Errorf("the project to remove has fault %q and folders %v", leaving.Fault, leaving.Roots)
			}
			change, err := registry.DetachRoot(t.Context(), "broken", "broken-root")
			testutil.FailErr(t, "remove the folder", err)
			_, err = registry.Get(t.Context(), "broken")
			if len(change.After.Roots) != 0 || (change.After.Fault == "") != heals[name] || (err == nil) != heals[name] {
				t.Errorf("without its folder the project has fault %q and folders %v, and opening it says %v", change.After.Fault, change.After.Roots, err)
			}
		})
	}
}
