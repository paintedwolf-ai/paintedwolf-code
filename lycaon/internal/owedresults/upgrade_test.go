package owedresults_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testutil"
)

// An upgrade owes a session the settled jobs the host never finished handling,
// once each, and none of them starts a turn.
func TestUpgradeOwesUndeliveredJobsWithoutStartingTurns(t *testing.T) {
	ctx := t.Context()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "upgrade-corpus", "1.0.2", "store.db"))
	testutil.FailErr(t, "read released store", err)
	path := filepath.Join(t.TempDir(), "store.db")
	testutil.FailErr(t, "copy released store", os.WriteFile(path, raw, 0o600))
	released, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open released store", err)
	for _, status := range []string{"complete", "failed", "canceled", "pending", "delivered"} {
		stored := status
		if status == "delivered" {
			stored = "complete"
		}
		_, err = released.ExecContext(ctx, `INSERT INTO worker_jobs (id, project_id, parent_session_id, agent_type, status, prompt, brief, created_at, completed_at, result_json, error)
			SELECT ?1, project_id, id, 'explorer', ?2, 'work', 'work', '2026-01-01T00:00:00Z', CASE WHEN ?2 = 'pending' THEN NULL ELSE '2026-01-01T00:01:00Z' END,
				CASE WHEN ?2 = 'complete' THEN '{"status":"complete"}' END, CASE WHEN ?2 = 'failed' THEN 'model refused' ELSE '' END
			FROM sessions WHERE parent_session_id IS NULL ORDER BY id LIMIT 1`, "job-"+status, stored)
		testutil.FailErr(t, "insert "+status+" job", err)
	}
	_, err = released.ExecContext(ctx, `INSERT INTO worker_outcome_deliveries (worker_job_id, delivered_at) VALUES ('job-delivered', '2026-01-01T00:02:00Z')`)
	testutil.FailErr(t, "deliver one job", err)
	testutil.FailErr(t, "close released store", released.Close())
	testutil.FailErr(t, "upgrade", db.UpgradeStaged(ctx, path))
	upgraded, err := db.OpenReadOnly(ctx, path)
	testutil.FailErr(t, "open upgraded store", err)
	defer func() { _ = upgraded.Close() }()
	for _, status := range []string{"complete", "failed", "canceled", "pending", "delivered"} {
		var rows, starting int
		testutil.FailErr(t, "count owed rows", upgraded.QueryRowContext(ctx,
			`SELECT count(*), COALESCE(sum(starts_turn), 0) FROM owed_results WHERE source_id = ? AND closed_at IS NULL`, "job-"+status).Scan(&rows, &starting))
		want := 1
		if status == "pending" || status == "delivered" {
			want = 0
		}
		if rows != want || starting != 0 {
			t.Errorf("%s job: %d rows, %d start a turn; want %d rows and none", status, rows, starting, want)
		}
	}
}
