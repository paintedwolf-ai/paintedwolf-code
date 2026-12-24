package db

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A released store says of a held job only that it is held. The upgrade says
// what each one waits for, and holds what is ready in a paused run.
func TestUpgradeSaysWhatEachHeldJobWaitsFor(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(corpusDir(), "1.0.2", "store.db"))
	testutil.FailErr(t, "read released store", err)
	path := filepath.Join(t.TempDir(), "store.db")
	testutil.FailErr(t, "copy released store", os.WriteFile(path, raw, 0o600))
	src, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open released store", err)
	exec := func(label, query string, args ...any) {
		t.Helper()
		_, err := src.ExecContext(t.Context(), query, args...)
		testutil.FailErr(t, label, err)
	}
	var project, owner string
	testutil.FailErr(t, "read project", src.QueryRowContext(t.Context(), `SELECT id FROM projects LIMIT 1`).Scan(&project))
	testutil.FailErr(t, "read owner", src.QueryRowContext(t.Context(), `SELECT id FROM people LIMIT 1`).Scan(&owner))
	const at = "2026-10-01T10:00:00Z"
	for _, status := range []string{"paused", "running"} {
		exec("insert session", `INSERT INTO sessions (id, project_id, owner_person_id, posture, created_at, activity_at, updated_at)
			VALUES (?, ?, ?, 'build', ?, ?, ?)`, "chat-"+status, project, owner, at, at, at)
		exec("insert run", `INSERT INTO workflow_runs (id, session_id, project_id, workflow_id, workflow_version, current_phase, status, created_at, updated_at)
			VALUES (?, ?, ?, 'plan', '1.0.0', 'plan', ?, ?, ?)`, "run-"+status, "chat-"+status, project, status, at, at)
	}
	want := map[string][2]string{}
	job := func(id, run, status, result string, wantStatus, wantReason string) {
		t.Helper()
		exec("insert job "+id, `INSERT INTO worker_jobs (id, project_id, parent_session_id, workflow_run_id, agent_type, status, prompt, brief, result_json, created_at)
			VALUES (?, ?, ?, ?, 'implementer', ?, 'prompt', 'brief', NULLIF(?, ''), ?)`, id, project, "chat-"+run, "run-"+run, status, result, at)
		want[id] = [2]string{wantStatus, wantReason}
	}
	const asked = `{"status":"needs_decision"}`
	job("held-by-pause", "paused", "held", "", "held", "pause")
	job("asked-in-paused", "paused", "held", asked, "held", "decision")
	job("ready-in-paused", "paused", "pending", "", "held", "pause")
	job("running-in-paused", "paused", "running", "", "running", "")
	job("asked-in-running", "running", "held", asked, "held", "decision")
	job("ready-in-running", "running", "pending", "", "pending", "")
	testutil.FailErr(t, "close released store", src.Close())

	testutil.FailErr(t, "upgrade", UpgradeStaged(t.Context(), path))
	reader, err := OpenReadOnly(t.Context(), path)
	testutil.FailErr(t, "open upgraded store", err)
	defer reader.Close()
	for id, expected := range want {
		var got [2]string
		testutil.FailErr(t, "read "+id, reader.QueryRowContext(t.Context(),
			`SELECT status, hold_reason FROM worker_jobs WHERE id = ?`, id).Scan(&got[0], &got[1]))
		if got != expected {
			t.Errorf("%s = %v, want %v", id, got, expected)
		}
	}
	for run, holds := range map[string]bool{"run-paused": true, "run-running": false} {
		var got bool
		testutil.FailErr(t, "read "+run, reader.QueryRowContext(t.Context(), `SELECT holds_workers FROM workflow_runs WHERE id = ?`, run).Scan(&got))
		if got != holds {
			t.Errorf("%s holds its workers = %t, want %t", run, got, holds)
		}
	}
}
