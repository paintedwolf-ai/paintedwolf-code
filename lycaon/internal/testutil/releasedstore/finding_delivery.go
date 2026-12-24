package releasedstore

import (
	"database/sql"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// SeedFindingDelivery gives a released store's worker job a cursor over its
// chat's findings: two it was shown, one of its own, and one after the cursor.
func SeedFindingDelivery(t *testing.T, database *sql.DB) {
	t.Helper()
	ctx := t.Context()
	var existing int
	testutil.FailErr(t, "count finding deliveries", database.QueryRowContext(ctx, `SELECT COUNT(*) FROM worker_finding_delivery`).Scan(&existing))
	if existing > 0 {
		return
	}
	var job, chat string
	testutil.FailErr(t, "read worker job", database.QueryRowContext(ctx, `SELECT id, parent_session_id FROM worker_jobs WHERE parent_session_id IS NOT NULL AND child_session_id IS NOT NULL ORDER BY id LIMIT 1`).Scan(&job, &chat))
	const after = "2099-01-01T00:00:00.000000000Z"
	var cursor int64
	for _, finding := range []struct {
		agent, summary string
		delivered      bool
	}{{"peer", "first shown", true}, {job, "its own", true}, {"peer", "second shown", true}, {"peer", "not shown", false}} {
		inserted, err := database.ExecContext(ctx, `INSERT INTO findings(session_id, agent, summary, ref, body, created_at) VALUES (?, ?, ?, 'a.go', '', ?)`, chat, finding.agent, finding.summary, after)
		testutil.FailErr(t, "seed released finding", err)
		if finding.delivered {
			cursor, err = inserted.LastInsertId()
			testutil.FailErr(t, "read finding id", err)
		}
	}
	_, err := database.ExecContext(ctx, `INSERT INTO worker_finding_delivery(worker_job_id, response_id, cursor, notes_json) VALUES (?, 'response', ?, '[]')`, job, cursor)
	testutil.FailErr(t, "seed released finding delivery", err)
}
