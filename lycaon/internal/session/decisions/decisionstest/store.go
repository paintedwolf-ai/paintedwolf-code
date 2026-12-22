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
	ordinals := map[string]int{}
	for _, job := range jobs {
		testdbseed.InsertWorkerJob(t, database, job.ID, job.Child)
		workerID := "w-" + job.Child
		ordinals[job.Child]++
		if ordinals[job.Child] == 1 {
			_, err := database.ExecContext(t.Context(), `
				INSERT INTO workers (id, project_id, session_id, name, agent_type, scope_mode, child_session_id, created_at)
				VALUES (?, ?, ?, ?, 'implementer', 'write', ?, ?)`,
				workerID, testdbseed.DefaultProjectID, job.Child, workerID, job.Child, now)
			testutil.FailErr(t, "seed worker in decisionstest", err)
		}
		_, err := database.ExecContext(t.Context(), `
			INSERT INTO worker_rounds (worker_id, ordinal, job_id, brief, started_at)
			VALUES (?, ?, ?, 'work', ?)`,
			workerID, ordinals[job.Child], job.ID, now)
		testutil.FailErr(t, "seed worker round in decisionstest", err)
	}
	return decisions.NewSQL(database)
}
