package workertopology_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// An engine that starts decides every hold that an earlier process left behind,
// and leaves the holds that something will still end.
func TestStartSettlesHoldsLeftBehind(t *testing.T) {
	unadmitted := func(f *canceledRun) string {
		jobID, err := f.sql.Enqueue(f.t.Context(), api.WorkerTask{
			Status: api.WorkerStatusHeld, HoldReason: string(workerstate.HeldForRound),
			ProjectID: testdbseed.DefaultProjectID, ParentSessionID: f.run.SessionID,
			AgentType: "implementer", Prompt: "fixture", Brief: "fixture",
		})
		testutil.FailErr(f.t, "enqueue a held job", err)
		return jobID
	}
	hold := func(f *canceledRun, reason workerstate.HoldReason) string {
		jobID := f.dispatch()
		_, err := f.sqlDB.ExecContext(f.t.Context(), `UPDATE worker_jobs SET status = 'held', hold_reason = ? WHERE id = ?`, string(reason), jobID)
		testutil.FailErr(f.t, "hold the job", err)
		return jobID
	}
	for _, tc := range []struct {
		name string
		job  func(f *canceledRun) string
		want api.WorkerStatus
	}{
		{"round recorded", func(f *canceledRun) string { return hold(f, workerstate.HeldForRound) }, api.WorkerStatusPending},
		{"round never recorded", unadmitted, api.WorkerStatusCanceled},
		{"pause that is over", func(f *canceledRun) string { return hold(f, workerstate.HeldByPause) }, api.WorkerStatusCanceled},
		{"paused run", func(f *canceledRun) string { jobID := f.dispatch(); f.pause(); return jobID }, api.WorkerStatusHeld},
		{"open question", func(f *canceledRun) string { return f.askForADecision() }, api.WorkerStatusHeld},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCanceledRun(t, 1)
			jobID := tc.job(f)
			for range 2 {
				testutil.FailErr(t, "settle the holds left behind", f.sql.SettleLeftHeldJobs(t.Context()))
				task, ok, err := f.tasks.ReadTask(t.Context(), jobID)
				if err != nil || !ok {
					t.Fatalf("read job: found=%v err=%v", ok, err)
				}
				if task.Status != tc.want {
					t.Errorf("job is %q, want %q", task.Status, tc.want)
				}
			}
		})
	}
}
