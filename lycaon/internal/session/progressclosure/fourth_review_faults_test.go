package progressclosure_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

// A failed round's result can be acknowledged.
func TestAFailedRoundsResultIsAcknowledged(t *testing.T) {
	f := newAckFixture(t)
	now := timelayout.Format(time.Now().UTC())
	_, err := f.sqlDB.ExecContext(t.Context(), `INSERT INTO sessions (
			id, project_id, owner_person_id, posture, status, parent_session_id, created_at, activity_at, updated_at, root_session_id
		) VALUES ('child-fail', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'session', ?, ?, ?, 'session')`,
		testdbseed.DefaultProjectID, now, now, now)
	testutil.FailErr(t, "insert child session", err)

	actor := workerrecords.Actor{SessionID: "session", Role: workerrecords.RoleCoordinator, PrincipalID: "session"}
	w, err := f.records.CreateWorker(t.Context(), actor, workerrecords.Op{ID: "create-fail"}, workerrecords.WorkerSpec{
		Name: "fixer", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: "child-fail",
	})
	testutil.FailErr(t, "create worker", err)
	_, err = f.sqlDB.ExecContext(t.Context(), `INSERT INTO worker_jobs (
			id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at
		) VALUES ('job-fail', ?, 'session', 'child-fail', 'implementer', 'running', 'prompt', 'brief', ?)`,
		testdbseed.DefaultProjectID, now)
	testutil.FailErr(t, "insert job", err)
	round, err := f.records.AdmitRound(t.Context(), actor, workerrecords.Op{ID: "admit-fail"}, w.WorkerID, workerrecords.RoundSpec{
		JobID: "job-fail", ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit round", err)
	handle := fmt.Sprintf("fixer#%d", round.Ordinal)
	_, err = f.sqlDB.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'failed', completed_at = ? WHERE id = 'job-fail'`, now)
	testutil.FailErr(t, "fail job", err)
	_, err = f.sqlDB.ExecContext(t.Context(), `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, 'job-fail', 'failed', ?)`,
		handle, now)
	testutil.FailErr(t, "insert failed result", err)
	_, err = db.New(f.sqlDB).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{
		SettledAt: db.NullString(now), CheckpointID: "", JobID: "job-fail",
	})
	testutil.FailErr(t, "settle failed round", err)

	_, err = f.commitRows(t, "failed", acknowledgement(handle))
	testutil.FailErr(t, "acknowledge failed result", err)
	disps, err := f.records.Dispositions(t.Context(), actor, w.WorkerID)
	testutil.FailErr(t, "read dispositions", err)
	if len(disps) != 1 || disps[0].AccountedAt == "" {
		t.Fatalf("dispositions = %+v, want accounted failed result", disps)
	}
}
