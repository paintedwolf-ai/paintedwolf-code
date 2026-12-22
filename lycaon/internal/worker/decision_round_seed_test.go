package worker

import (
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testutil"
)

// seedTestWorkerRoundForJob ensures jobID has an authoritative workers +
// worker_rounds binding so sessiondecisions.SQL.Put can record its round.
func seedTestWorkerRoundForJob(t *testing.T, database db.Handle, jobID string) {
	t.Helper()
	var projectID, parentID, childID string
	err := database.QueryRowContext(t.Context(), `
		SELECT project_id, COALESCE(parent_session_id, ''), COALESCE(child_session_id, '')
		FROM worker_jobs WHERE id = ?`, jobID).Scan(&projectID, &parentID, &childID)
	testutil.FailErr(t, "lookup worker job for round seed", err)
	if parentID == "" {
		parentID = childID
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	workerID := "w-seed-" + jobID
	_, err = database.ExecContext(t.Context(), `
		INSERT INTO workers (id, project_id, session_id, name, agent_type, scope_mode, operation_id, created_at, updated_at)
		VALUES (?, ?, ?, ?, 'implementer', 'write', ?, ?, ?)
		ON CONFLICT(id) DO NOTHING`,
		workerID, projectID, parentID, workerID, "op-w-"+jobID, now, now)
	testutil.FailErr(t, "seed worker for decision test", err)
	_, err = database.ExecContext(t.Context(), `
		INSERT INTO worker_rounds (worker_id, ordinal, job_id, execution_target, operation_id, created_at, brief)
		VALUES (?, 1, ?, 'local', ?, ?, 'work')
		ON CONFLICT(worker_id, ordinal) DO NOTHING`,
		workerID, jobID, "op-r-"+jobID, now)
	testutil.FailErr(t, "seed worker round for decision test", err)
}
