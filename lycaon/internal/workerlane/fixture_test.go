package workerlane_test

import (
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerseed"
	"github.com/lycaon/lycaon/pkg/api"
)

type roundFixture struct {
	db       *db.Store
	queue    *worker.SQLQueue
	records  *workerrecords.Store
	ws       *fakeWorkspaces
	lanes    *workerlane.Service
	actor    workerrecords.Actor
	workerID string
	// first is the result of the worker's first round.
	first string
}

// newRoundFixture has a worker with a prepared lane and one settled round on
// job-1.
func newRoundFixture(t *testing.T) *roundFixture {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "lane.db")
	testdbseed.InsertSession(t, sqlDB, "coord", testdbseed.DefaultProjectID)
	records := workerrecords.New(sqlDB)
	actor := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
	w, err := records.CreateWorker(t.Context(), actor, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite})
	testutil.FailErr(t, "create worker", err)
	ws := &fakeWorkspaces{base: t.TempDir()}
	f := &roundFixture{db: sqlDB, queue: worker.NewSQLServices(sqlDB, 0).Queue, records: records, ws: ws, lanes: workerlane.New(ws, records), actor: actor, workerID: w.WorkerID}
	// As in production: the round is admitted when its job is enqueued and
	// its lane prepared when the job is claimed, before it settles.
	job := f.startRound(t, "job-1")
	_, err = f.lanes.Admit(t.Context(), workerlane.Request{Actor: actor, Op: workerrecords.Op{ID: "admit-1"}, WorkerID: w.WorkerID, Facts: workerlane.Facts{Write: true}})
	testutil.FailErr(t, "prepare lane", err)
	f.first = f.settleRound(t, job, "cp-job-1")
	return f
}

// round runs a whole round on a new job, with checkpoint when it made changes,
// and returns its result.
func (f *roundFixture) round(t *testing.T, jobID, checkpoint string) string {
	t.Helper()
	return f.settleRound(t, f.startRound(t, jobID), checkpoint)
}

func (f *roundFixture) startRound(t *testing.T, jobID string) *api.WorkerTask {
	t.Helper()
	workerseed.SendNext(t, f.db, f.queue, f.workerID, api.WorkerTask{ID: jobID, ParentSessionID: f.actor.SessionID, AgentType: "implementer", Prompt: "p", Brief: "b"})
	return workerseed.Claim(t, f.queue, jobID)
}

// settleRound completes the job. Its checkpoint is a name only: these tests
// hold no branch the completion could have captured one from.
func (f *roundFixture) settleRound(t *testing.T, job *api.WorkerTask, checkpoint string) string {
	t.Helper()
	round := workerseed.Finish(t, f.db, f.queue, job, api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete)})
	_, err := f.db.ExecContext(t.Context(), `UPDATE worker_rounds SET checkpoint_id = ? WHERE job_id = ?`, checkpoint, job.ID)
	testutil.FailErr(t, "name the checkpoint", err)
	return round.ResultID
}
