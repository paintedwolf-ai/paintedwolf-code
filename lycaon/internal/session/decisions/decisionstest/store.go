// Package decisionstest opens a worker decision store on a fixture database.
package decisionstest

import (
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Job names a worker job and its child session.
type Job struct{ ID, Child string }

// New returns the SQL decision store on a fresh fixture database holding each
// named job, child session, and authoritative worker round binding.
func New(t testing.TB, jobs ...Job) *decisions.SQL {
	t.Helper()
	database := testdbfixture.Open(t, "decisions.db")
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, job := range jobs {
		testdbseed.InsertWorkerJob(t, database, job.ID, job.Child)
		var parentID string
		err := database.QueryRowContext(t.Context(),
			`SELECT COALESCE(parent_session_id, '') FROM worker_jobs WHERE id = ?`, job.ID).Scan(&parentID)
		testutil.FailErr(t, "lookup worker job parent in decisionstest", err)
		if parentID == "" {
			parentID = job.Child
			_, err = database.ExecContext(t.Context(),
				`UPDATE worker_jobs SET parent_session_id = ? WHERE id = ?`, parentID, job.ID)
			testutil.FailErr(t, "bind worker job parent in decisionstest", err)
		}
		workerID := "w-" + job.ID
		_, err = database.ExecContext(t.Context(), `
			INSERT INTO workers (id, project_id, session_id, name, agent_type, scope_mode, operation_id, created_at, updated_at)
			VALUES (?, ?, ?, ?, 'implementer', 'write', ?, ?, ?)`,
			workerID, testdbseed.DefaultProjectID, parentID, workerID, "op-w-"+job.ID, now, now)
		testutil.FailErr(t, "seed worker in decisionstest", err)
		_, err = database.ExecContext(t.Context(), `
			INSERT INTO worker_rounds (worker_id, ordinal, job_id, execution_target, operation_id, created_at, brief)
			VALUES (?, 1, ?, 'local', ?, ?, 'work')`,
			workerID, job.ID, "op-r-"+job.ID, now)
		testutil.FailErr(t, "seed worker round in decisionstest", err)
	}
	return decisions.NewSQL(database)
}
