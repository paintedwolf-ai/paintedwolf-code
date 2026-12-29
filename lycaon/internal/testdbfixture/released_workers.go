package testdbfixture

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testutil"
)

// ReleasedWorkers upgrades each published store with a mix of settled jobs.
// Two jobs shared a folder, and one captured its own immutable overlay.
func ReleasedWorkers(t *testing.T, check func(*testing.T, *db.Store, string)) {
	t.Helper()
	corpus := filepath.Join(testutil.CheckoutRoot(t), "lycaon", "testdata", "upgrade-corpus")
	entries, err := os.ReadDir(corpus)
	testutil.FailErr(t, "list released stores", err)
	count := 0
	for _, version := range entries {
		if !version.IsDir() || version.Name() == "candidate" {
			continue
		}
		count++
		t.Run(version.Name(), func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join(corpus, version.Name(), "store.db"))
			testutil.FailErr(t, "read released store", err)
			dir := t.TempDir()
			root, err := os.OpenRoot(dir)
			testutil.FailErr(t, "open temporary store directory", err)
			writeErr := root.WriteFile("store.db", data, 0o600)
			testutil.FailErr(t, "close temporary store directory", root.Close())
			testutil.FailErr(t, "copy released store", writeErr)
			path := filepath.Join(dir, "store.db")
			project := seedReleasedWorkers(t, path)
			testutil.FailErr(t, "upgrade workers", db.UpgradeStaged(t.Context(), path))
			check(t, OpenPath(t, path), project)
		})
	}
	if count == 0 {
		t.Fatal("no released stores")
	}
}

func seedReleasedWorkers(t *testing.T, path string) string {
	t.Helper()
	src, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open released store", err)
	defer func() { testutil.FailErr(t, "close released store", src.Close()) }()
	var project, owner string
	testutil.FailErr(t, "read project", src.QueryRowContext(t.Context(), "SELECT id FROM projects LIMIT 1").Scan(&project))
	testutil.FailErr(t, "read owner", src.QueryRowContext(t.Context(), "SELECT id FROM people WHERE role = 'owner'").Scan(&owner))
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := src.ExecContext(t.Context(), query, args...)
		testutil.FailErr(t, "seed released workers", err)
	}
	const at = "2026-10-01T10:00:00Z"
	exec(`INSERT INTO sessions (id, project_id, owner_person_id, posture, created_at, activity_at, updated_at)
		VALUES ('coord', ?, ?, 'build', ?, ?, ?)`, project, owner, at, at, at)
	for _, job := range []struct {
		id, folder string
		merge      any
	}{
		{"waiting", "own", "pending"},
		{"captured", "pair", "pending"},
		{"shared", "pair", "pending"},
		{"saved", "saved", "merged"},
		{"empty", "empty", "merged"},
		{"quiet", "quiet", nil},
	} {
		exec(`INSERT INTO worker_jobs (id, project_id, parent_session_id, agent_type, status, prompt, brief, scope_json,
			created_at, completed_at, merge_status, workspace_relpath, overlay_id)
			VALUES (?, ?, 'coord', 'implementer', 'complete', 'prompt', 'brief', '{"mode":"write"}', ?, ?, ?, ?, ?)`,
			job.id, project, at, at, job.merge, "worker-branches/fixture/"+job.folder, "result-"+job.id)
		exec(`INSERT INTO worker_results (id, worker_job_id, status, created_at)
			VALUES (?, ?, 'complete', ?)`, "result-"+job.id, job.id, at)
	}
	exec(`INSERT INTO landed_changes (id, worker_job_id, canonical_path, changed_paths_json, created_at)
		VALUES ('receipt', 'saved', '/repo', '["a.go"]', ?), ('no-files', 'empty', '/repo', '[]', ?)`, at, at)
	exec(`INSERT INTO worker_baselines (id, job_id, created_at) VALUES ('12345678-1234-4123-a123-123456780001', 'captured', ?)`, at)
	exec(`UPDATE worker_jobs SET workspace_overlay_id = '12345678-1234-4123-a123-123456780001' WHERE id = 'captured'`)
	return project
}
