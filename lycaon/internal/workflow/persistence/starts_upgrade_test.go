package persistence_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
)

// Workflows that were open before the upgrade keep their answer to the question
// whether a person started them, and keep their own variables.
func TestOpenWorkflowsKeepWhoStartedThemOverTheUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "upgrade-corpus", "1.0.2", "store.db"))
	testutil.FailErr(t, "read released store", err)
	testutil.FailErr(t, "copy released store", os.WriteFile(path, raw, 0o600))
	released, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open released store", err)

	runs := []struct {
		id, parent, policy, status, vars string
		person                           bool
	}{
		{id: "running", status: "running", vars: `{"topic":"kept"}`, person: true},
		{id: "paused", status: "paused", vars: "", person: true},
		{id: "waits-for-child", status: "paused_on_child", vars: "null", person: true},
		{id: "child", parent: "waits-for-child", status: "running", vars: "{}", person: true},
		{id: "attached", policy: "session_create", status: "paused_on_child", vars: `{"topic":"kept"}`},
		{id: "attached-child", parent: "attached", status: "running", vars: "{}"},
	}
	for _, run := range runs {
		// A chat has one open run and one open child, so each family has its own.
		chat := run.id
		if run.parent != "" {
			chat = run.parent
		} else {
			_, err = released.Exec(`INSERT INTO sessions (id, project_id, owner_person_id, posture, created_at, activity_at, updated_at)
				SELECT ?, project_id, owner_person_id, posture, created_at, activity_at, updated_at FROM sessions LIMIT 1`, chat)
			testutil.FailErr(t, "seed the chat of "+run.id, err)
		}
		_, err = released.Exec(`INSERT INTO workflow_runs (id, session_id, project_id, workflow_id, workflow_version, attach_policy,
				status, parent_run_id, current_phase, vars_json, created_at, updated_at)
			SELECT ?, id, project_id, 'fixture', '1', ?, ?, NULLIF(?, ''), 'work', ?, created_at, updated_at FROM sessions WHERE id = ?`,
			run.id, run.policy, run.status, run.parent, run.vars, chat)
		testutil.FailErr(t, "seed run "+run.id, err)
	}
	testutil.FailErr(t, "close released store", released.Close())
	testutil.FailErr(t, "upgrade store", db.UpgradeStaged(t.Context(), path))

	upgraded, err := db.Open(path)
	testutil.FailErr(t, "open upgraded store", err)
	defer func() { testutil.FailErr(t, "close upgraded store", upgraded.Close()) }()
	store := workflowpersistence.New(upgraded)
	for _, run := range runs {
		person, err := runstate.StartedByPerson(t.Context(), store.Runs, run.id)
		testutil.FailErr(t, "read who started "+run.id, err)
		if person != run.person {
			t.Errorf("%s: started by a person = %t, want %t", run.id, person, run.person)
		}
		if run.vars != `{"topic":"kept"}` {
			continue
		}
		vars, err := store.Runs.GetScaffoldVars(t.Context(), run.id)
		testutil.FailErr(t, "read the variables of "+run.id, err)
		if vars["topic"] != "kept" {
			t.Errorf("%s lost its variables: %v", run.id, vars)
		}
	}
}
