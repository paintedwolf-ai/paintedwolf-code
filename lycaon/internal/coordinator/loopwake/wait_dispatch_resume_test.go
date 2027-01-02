package loopwake

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

const parkedWorkerJob = "parked-job"

// parkedWorkerFixture is one worker round whose session parks its calls.
type parkedWorkerFixture struct {
	*parkFixture
	records     *workerrecords.Store
	coord       workerrecords.Actor
	workerID    string
	workerJobID string
}

func newParkedWorkerFixture(t *testing.T) *parkedWorkerFixture {
	t.Helper()
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "coord", testdbseed.DefaultProjectID)
	const at = "2026-11-14T00:00:00Z"
	_, err := database.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'implementer', ?, ?, ?, 'coord', NULL)`, parkSession, testdbseed.DefaultProjectID, at, at, at)
	testutil.FailErr(t, "insert worker session", err)
	_, err = database.ExecContext(t.Context(), `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES (?, ?, 'coord', ?, 'implementer', 'running', 'p', 'b', ?)`, parkedWorkerJob, testdbseed.DefaultProjectID, parkSession, at)
	testutil.FailErr(t, "insert worker job", err)
	f := &parkedWorkerFixture{
		parkFixture: newParkFixtureOn(t, database), records: workerrecords.New(database),
		coord: workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"},
	}
	f.workerJobID = parkedWorkerJob
	w, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{Name: "builder", AgentType: "implementer", ScopeMode: "write", ChildSessionID: parkSession})
	testutil.FailErr(t, "create worker", err)
	f.workerID = w.WorkerID
	_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit"}, f.workerID, workerrecords.RoundSpec{JobID: parkedWorkerJob, ExecutionTarget: "local"})
	testutil.FailErr(t, "admit round", err)
	return f
}
