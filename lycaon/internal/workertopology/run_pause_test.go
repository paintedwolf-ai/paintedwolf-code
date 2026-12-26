package workertopology_test

import (
	"errors"
	"testing"
	"time"

	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// onPause gives the run's workflow its own settings for a pause.
func onPause(controls workflowdef.PauseControls) func(*workflow.RunManager) {
	return func(mgr *workflow.RunManager) {
		entries := mgr.Resolver.Overlay.All()
		key := workflowdef.ManifestKey("options", "1.0.1")
		manifest := entries[key]
		manifest.Controls.OnPause = &controls
		entries[key] = manifest
		mgr.Resolver.Overlay = workflowdef.NewRegistry(entries)
	}
}

func (f *canceledRun) pause() {
	f.t.Helper()
	paused, err := f.mgr.Controls.Pause(f.t.Context(), f.run.ID, "paused by a person")
	testutil.FailErr(f.t, "pause the run", err)
	if paused.Status != api.WorkflowRunStatusPaused {
		f.t.Fatalf("run = %q, want paused", paused.Status)
	}
}

func (f *canceledRun) resume() {
	f.t.Helper()
	_, err := f.mgr.Controls.Resume(f.t.Context(), f.run.ID)
	testutil.FailErr(f.t, "resume the run", err)
}

func (f *canceledRun) dispatch() string {
	f.t.Helper()
	unit, err := f.rt.DispatchUnit(f.t.Context(), f.batch.ID, f.units[0].ID, nil)
	testutil.FailErr(f.t, "dispatch", err)
	return unit.JobID
}

func (f *canceledRun) claim() *api.WorkerTask {
	f.t.Helper()
	claimed, err := f.sql.ClaimNext(f.t.Context(), worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "fixture", ExecutionTarget: api.ExecutionTargetLocal})
	if errors.Is(err, worker.ErrNoPendingJobs) {
		return nil
	}
	testutil.FailErr(f.t, "claim", err)
	return claimed
}

func (f *canceledRun) requireStarts(jobID, when string) {
	f.t.Helper()
	if claimed := f.claim(); claimed == nil || claimed.ID != jobID {
		f.t.Errorf("%s: started %+v, want job %s", when, claimed, jobID)
	}
}

func (f *canceledRun) requireHeld(jobID, when string) {
	f.t.Helper()
	task, ok, err := f.tasks.ReadTask(f.t.Context(), jobID)
	if err != nil || !ok {
		f.t.Fatalf("read job: found=%v err=%v", ok, err)
	}
	if task.Status != api.WorkerStatusHeld {
		f.t.Errorf("%s: job is %q, want held", when, task.Status)
	}
	if claimed := f.claim(); claimed != nil {
		f.t.Errorf("%s: job %s started", when, claimed.ID)
	}
}

// askForADecision dispatches the first unit and lets its worker ask the person.
func (f *canceledRun) askForADecision() string {
	t := f.t
	t.Helper()
	jobID := f.dispatch()
	testdbseed.InsertChildSession(t, f.sqlDB, "asking", f.run.SessionID)
	testutil.FailErr(t, "bind the child", f.sql.SetChildSessionID(t.Context(), jobID, "asking"))
	testutil.FailErr(t, "ask", sessiondecisions.NewSQL(f.sqlDB).Put(t.Context(), api.WorkerDecisionRequest{
		WorkerID: jobID, ChildSessionID: "asking", Question: "Which one?", Options: []string{"one", "two"},
	}))
	won, err := f.sql.Complete(t.Context(), f.claim(), api.WorkerResult{Status: string(api.WorkerSummaryStatusNeedsDecision), Summary: "which one"})
	if err != nil || !won {
		t.Fatalf("suspend = %v, %v", won, err)
	}
	if waiting, err := f.rt.GetUnit(t.Context(), f.batch.ID, f.units[0].ID); err != nil || waiting.Status.IsTerminal() {
		t.Fatalf("unit that waits for a decision = %+v, %v; want it open", waiting, err)
	}
	return jobID
}

func (f *canceledRun) answer() {
	f.t.Helper()
	asked, ok, err := sessiondecisions.NewSQL(f.sqlDB).Get(f.t.Context(), "asking")
	if err != nil || !ok {
		f.t.Fatalf("read the question: found=%v err=%v", ok, err)
	}
	testutil.FailErr(f.t, "answer", worker.NewSQLDecisionResolver(store.NewSQL(f.sqlDB), f.sql).Resolve(f.t.Context(), asked, api.Message{
		ID: "answer", Role: api.MessageRoleUser, Content: "one",
	}))
}

// readyBesideAPause is each way in which a job becomes ready, with the pause
// between its last two steps.
var readyBesideAPause = []struct {
	name string
	job  func(f *canceledRun) string
}{
	{"queued before", func(f *canceledRun) string {
		jobID := f.dispatch()
		f.pause()
		return jobID
	}},
	{"dispatch under way", func(f *canceledRun) string {
		f.queue.set(func(q *interceptQueue) { q.onBeforeRel = func() error { f.pause(); return nil } })
		return f.dispatch()
	}},
	{"question answered", func(f *canceledRun) string {
		jobID := f.askForADecision()
		f.pause()
		f.answer()
		return jobID
	}},
	{"repeat after a failure", func(f *canceledRun) string {
		jobID := f.dispatch()
		claimed := f.claim()
		f.pause()
		won, err := f.sql.Retry(f.t.Context(), claimed, errors.New("provider failed"))
		if err != nil || !won {
			f.t.Fatalf("retry = %v, %v", won, err)
		}
		return jobID
	}},
	{"wait ended", func(f *canceledRun) string {
		jobID := f.dispatch()
		won, err := f.sql.Park(f.t.Context(), f.claim())
		if err != nil || !won {
			f.t.Fatalf("park = %v, %v", won, err)
		}
		f.pause()
		now := timelayout.Format(time.Now().UTC())
		_, err = f.sqlDB.ExecContext(f.t.Context(), `INSERT INTO wait_leases(id, session_id, project_id, worker_job_id, tool_call_id, profile_id, status, until_complete, conditions_json, created_at, updated_at, resolved_at)
			VALUES ('wait', ?, ?, ?, 'call', 'path-explorer', 'resolved', 0, '[]', ?, ?, ?)`, f.run.SessionID, testdbseed.DefaultProjectID, jobID, now, now, now)
		testutil.FailErr(f.t, "end the wait", err)
		resumed, err := f.sql.ResumeReadyWaits(f.t.Context())
		if err != nil || resumed != 1 {
			f.t.Fatalf("ended waits = %d, %v; want 1", resumed, err)
		}
		return jobID
	}},
}

// A paused run starts no worker, however its job became ready, and starts it
// when the run goes on.
func TestPausedRunStartsNothingUntilItGoesOn(t *testing.T) {
	for _, tc := range readyBesideAPause {
		t.Run(tc.name, func(t *testing.T) {
			f := newCanceledRun(t, 1)
			jobID := tc.job(f)
			f.requireHeld(jobID, "paused run")
			f.resume()
			f.requireStarts(jobID, "resumed run")
		})
	}
}

// pauseEnds is each way in which a pause ends without the run going on. None of
// them cancels the workers.
var pauseEnds = map[string]struct {
	configure func(*workflow.RunManager)
	end       func(f *canceledRun)
}{
	"the run completes": {end: func(f *canceledRun) { f.end(api.WorkflowRunStatusComplete) }},
	"the run fails":     {end: func(f *canceledRun) { f.end(api.WorkflowRunStatusFailed) }},
	"the run is stopped": {configure: keepWorkersOnStop, end: func(f *canceledRun) {
		f.cancel()
	}},
	"the session is stopped": {configure: keepWorkersOnStop, end: func(f *canceledRun) { f.stopSession() }},
}

func keepWorkersOnStop(mgr *workflow.RunManager) {
	entries := mgr.Resolver.Overlay.All()
	key := workflowdef.ManifestKey("options", "1.0.1")
	manifest := entries[key]
	manifest.Controls.OnStop = &workflowdef.StopControls{CancelWorkers: false}
	entries[key] = manifest
	mgr.Resolver.Overlay = workflowdef.NewRegistry(entries)
}

// end commits the end of the run as a phase or a failure does, with nothing
// said about its workers.
func (f *canceledRun) end(status api.WorkflowRunStatus) {
	f.t.Helper()
	run, err := f.mgr.Store.Runs.Get(f.t.Context(), f.run.ID)
	testutil.FailErr(f.t, "read the run", err)
	now := time.Now().UTC()
	run.Status, run.CompletedAt, run.UpdatedAt = status, &now, now
	if status == api.WorkflowRunStatusFailed {
		run.Failure = &api.WorkflowFailure{Code: "FIXTURE", Message: "fixture"}
	}
	testutil.FailErr(f.t, "end the run", f.mgr.Store.Commands.CommitCommand(f.t.Context(), run, runstate.CommandMutation{
		OperationID: "end", Kind: "end", InputDigest: "end",
	}))
}

// The end of a run ends its pause: a worker that the workflow does not cancel
// starts, and one that becomes ready later is not held for a pause that is over.
func TestRunThatEndsWhilePausedLetsItsWorkersGo(t *testing.T) {
	for how, tc := range pauseEnds {
		configure := []func(*workflow.RunManager){}
		if tc.configure != nil {
			configure = append(configure, tc.configure)
		}
		for _, ready := range readyBesideAPause {
			t.Run(how+"/"+ready.name, func(t *testing.T) {
				f := newCanceledRun(t, 1, configure...)
				jobID := ready.job(f)
				f.requireHeld(jobID, "paused run")
				tc.end(f)
				f.requireStarts(jobID, "ended run")
			})
		}
		t.Run(how+"/repeat after the end", func(t *testing.T) {
			f := newCanceledRun(t, 1, configure...)
			jobID := f.dispatch()
			claimed := f.claim()
			f.pause()
			tc.end(f)
			won, err := f.sql.Retry(t.Context(), claimed, errors.New("provider failed"))
			if err != nil || !won {
				t.Fatalf("retry = %v, %v", won, err)
			}
			f.requireStarts(jobID, "ended run")
		})
	}
}

// A workflow can let its queued workers start while its run is paused.
func TestPauseThatHoldsNothingLetsWorkersStart(t *testing.T) {
	for _, tc := range readyBesideAPause {
		t.Run(tc.name, func(t *testing.T) {
			f := newCanceledRun(t, 1, onPause(workflowdef.PauseControls{HoldPending: false}))
			f.requireStarts(tc.job(f), "paused run that holds nothing")
		})
	}
}

// Going on releases what the pause held, not a worker that waits for something else.
func TestResumedRunLeavesWhatThePauseDidNotHold(t *testing.T) {
	t.Run("a worker without its answer", func(t *testing.T) {
		f := newCanceledRun(t, 1)
		jobID := f.askForADecision()
		f.pause()
		f.resume()
		f.requireHeld(jobID, "resumed run")
		f.answer()
		f.requireStarts(jobID, "answered worker")
	})
	t.Run("a job whose round is not recorded", func(t *testing.T) {
		f := newCanceledRun(t, 1)
		f.queue.set(func(q *interceptQueue) {
			q.onAfterEnqueue = func(api.WorkerTask) {
				f.pause()
				f.resume()
				f.requireHeld(f.queue.jobs()[0], "resumed run")
			}
		})
		f.requireStarts(f.dispatch(), "dispatched worker")
	})
}
