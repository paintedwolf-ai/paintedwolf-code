// Package decisionstest opens a worker decision store on a fixture database.
package decisionstest

import (
	"testing"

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
	const parent = "decision-parent"
	if len(jobs) > 0 {
		testdbseed.InsertSession(t, database, parent, testdbseed.DefaultProjectID)
	}
	seenChild := map[string]bool{}
	for _, job := range jobs {
		if !seenChild[job.Child] {
			testdbseed.InsertChildSession(t, database, job.Child, parent)
			seenChild[job.Child] = true
		}
		testdbseed.InsertWorkerJob(t, database, job.ID, job.Child)
		_, err := database.ExecContext(t.Context(),
			`UPDATE worker_jobs SET parent_session_id = ? WHERE id = ?`, parent, job.ID)
		testutil.FailErr(t, "bind worker job parent", err)
		testdbseed.InsertWorkerRound(t, database, job.ID)
	}
	return decisions.NewSQL(database)
}
