package watch

import (
	"testing"

	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// nameWorker makes a stored job the next round of the named worker.
func nameWorker(t *testing.T, store *Store, worker, jobID string) {
	t.Helper()
	const now = "2026-11-23T12:00:00Z"
	for _, statement := range []string{
		`INSERT OR IGNORE INTO workers (id, project_id, session_id, name, child_session_id, agent_type, scope_mode, operation_id, created_at, updated_at)
			SELECT parent_session_id || ':' || ?1, project_id, parent_session_id, ?1, child_session_id, agent_type, 'write', 'spawn:' || ?1, ?3, ?3
			FROM worker_jobs WHERE id = ?2`,
		`UPDATE worker_rounds SET settled_at = ?3, legacy_folder_holders = 0 WHERE settled_at IS NULL AND job_id != ?2
			AND worker_id = (SELECT parent_session_id || ':' || ?1 FROM worker_jobs WHERE id = ?2)`,
		`INSERT INTO worker_rounds (worker_id, ordinal, job_id, execution_target, operation_id, created_at)
			SELECT w.id, 1 + (SELECT COUNT(*) FROM worker_rounds WHERE worker_id = w.id), ?2, 'local', 'round:' || ?2, ?3
			FROM workers w JOIN worker_jobs j ON j.id = ?2 AND w.id = j.parent_session_id || ':' || ?1`,
	} {
		_, err := store.db.ExecContext(t.Context(), statement, worker, jobID, now)
		testutil.FailErr(t, "name worker "+worker, err)
	}
}

// askDecision stores a decision as storeDecision does, tells the watches, and
// returns the occurrence they report.
func askDecision(t *testing.T, store *Store, parentID, worker, jobID string, req api.WorkerDecisionRequest) string {
	t.Helper()
	testutil.FailErr(t, "tell the watches", store.RecordWorkerDecisions(t.Context(), storeDecision(t, store, parentID, worker, jobID, req)))
	return askedOccurrence(t, store, parentID, jobID)
}

// askedOccurrence is the occurrence of the question a job waits on now.
func askedOccurrence(t *testing.T, store *Store, parentID, jobID string) string {
	t.Helper()
	open, err := OpenDecisions(t.Context(), store.db, parentID)
	testutil.FailErr(t, "read the open decisions", err)
	for _, decision := range open {
		if decision.JobID == jobID {
			return decision.occurrenceID()
		}
	}
	t.Fatalf("job %s waits on no decision", jobID)
	return ""
}

// storeDecision stores the question of the named worker's round, which it
// creates when there is none, and returns the worker's session.
func storeDecision(t *testing.T, store *Store, parentID, worker, jobID string, req api.WorkerDecisionRequest) string {
	t.Helper()
	var known int
	testutil.FailErr(t, "look for the job", store.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM worker_jobs WHERE id = ?`, jobID).Scan(&known))
	if known == 0 {
		child := parentID + ":" + worker
		testutil.FailErr(t, "look for the child", store.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sessions WHERE id = ?`, child).Scan(&known))
		if known == 0 {
			testdbseed.InsertChildSession(t, store.db, child, parentID)
		}
		_, err := store.db.ExecContext(t.Context(), `INSERT INTO worker_jobs
			(id, project_id, parent_session_id, child_session_id, agent_type, prompt, brief, status, created_at)
			VALUES (?, ?, ?, ?, 'implementer', 'work', 'work', 'running', '2026-11-23T12:00:00Z')`,
			jobID, testdbseed.DefaultProjectID, parentID, child)
		testutil.FailErr(t, "insert job", err)
		nameWorker(t, store, worker, jobID)
	}
	testutil.FailErr(t, "read the child", store.db.QueryRowContext(t.Context(),
		`SELECT child_session_id FROM worker_jobs WHERE id = ?`, jobID).Scan(&req.ChildSessionID))
	req.WorkerID = jobID
	if _, putErr := sessiondecisions.NewSQL(store.db).Put(t.Context(), req); putErr != nil {
		testutil.FailErr(t, "store the decision", putErr)
	}
	return req.ChildSessionID
}
