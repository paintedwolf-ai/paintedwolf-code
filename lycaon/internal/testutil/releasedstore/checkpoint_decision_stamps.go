package releasedstore

import (
	"database/sql"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// SeedCheckpointDecisionStamps populates a waiting decision stamp row in
// pre-revision-5 corpus copies that do not already hold one.
func SeedCheckpointDecisionStamps(t *testing.T, database *sql.DB) {
	t.Helper()
	ctx := t.Context()
	var version int
	testutil.FailErr(t, "read user_version", database.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version))
	if version >= 5 {
		return
	}
	var tableCount int
	testutil.FailErr(t, "check checkpoint_decision_stamps table", database.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema WHERE type='table' AND name='checkpoint_decision_stamps'`).Scan(&tableCount))
	if tableCount != 1 {
		return
	}
	var existing int
	testutil.FailErr(t, "count checkpoint_decision_stamps", database.QueryRowContext(ctx, `SELECT COUNT(*) FROM checkpoint_decision_stamps`).Scan(&existing))
	if existing > 0 {
		return
	}
	var sessionID string
	testutil.FailErr(t, "read session", database.QueryRowContext(ctx, `SELECT id FROM sessions ORDER BY id LIMIT 1`).Scan(&sessionID))
	const (
		decisionJSON = `{"checkpoint_id":"00000000-0000-4000-8000-000000000030","kind":"tool_approval","status":"approved","tool":"command","subject":"git status"}`
		at           = "2026-10-01T00:00:00.000000000Z"
	)
	_, err := database.ExecContext(ctx,
		`INSERT INTO checkpoint_decision_stamps(session_id, tool_call_id, decision_json, created_at) VALUES (?, 'call-corpus', ?, ?)`,
		sessionID, decisionJSON, at,
	)
	testutil.FailErr(t, "seed released checkpoint_decision_stamp", err)
}
