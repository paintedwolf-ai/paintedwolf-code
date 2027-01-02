package workerruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// editingExecutor changes a file in its workspace and then ends as stopped, which is how a round
// ends at a limit.
type editingExecutor struct {
	edit func(jobID string)
}

func (e editingExecutor) Execute(_ context.Context, task api.WorkerTask, _ worker.WorkerRunContext) (api.WorkerResult, error) {
	e.edit(task.ID)
	return api.WorkerResult{Status: string(api.WorkerStatusCanceled)}, nil
}

func (editingExecutor) AbortWorkerRuntime(context.Context, api.WorkerTask) error { return nil }

type ignoredOutcomes struct{}

func (ignoredOutcomes) OnWorkerComplete(context.Context, string, api.WorkerResult) error { return nil }
func (ignoredOutcomes) OnWorkerFailed(context.Context, string, error) error              { return nil }
func (ignoredOutcomes) OnOutcomeDelivered(context.Context, api.WorkerTask)               {}

func assertChangesKept(t *testing.T, f *engineFixture, jobID string) {
	t.Helper()
	got, ok := f.engine.Tasks.Get(jobID)
	if !ok || got.Status != api.WorkerStatusCanceled || got.MergeStatus != api.WorkerMergeStatusPending {
		t.Fatalf("stopped worker = %+v", got)
	}
	if got.Result == nil || got.Result.ChangeReport == nil || got.Result.ChangeReport.ChangesInRecoveryFolder ||
		!slices.Equal(got.Result.ChangeReport.ChangedPaths, []string{"app.txt"}) {
		t.Fatalf("result of the stopped worker = %+v", got.Result)
	}
	records, err := f.engine.Recovery.ListInterruptedRecords(workspace.BranchName(got.WorkspaceRoot))
	if err != nil || len(records) != 0 {
		t.Fatalf("recovery folder also holds the changes: %+v err=%v", records, err)
	}
}

// Whoever stops a worker, its result keeps what the worker changed.
func TestAStoppedWorkersResultKeepsItsChanges(t *testing.T) {
	const runID = "run-1"
	stops := map[string]func(*testing.T, *engineFixture, *api.WorkerTask){
		"person": func(t *testing.T, f *engineFixture, task *api.WorkerTask) {
			_, err := (&worker.CancelService{Queue: f.engine.Queue, Tasks: f.engine.Tasks}).CancelJob(t.Context(), task.ID, "stop")
			testutil.FailErr(t, "stop", err)
		},
		"coordinator": func(t *testing.T, f *engineFixture, task *api.WorkerTask) {
			_, err := (&worker.CancelService{Queue: f.engine.Queue, Tasks: f.engine.Tasks}).CancelForSession(t.Context(), task.ParentSessionID, task.ID, "stop")
			testutil.FailErr(t, "stop", err)
		},
		"run": func(t *testing.T, f *engineFixture, task *api.WorkerTask) {
			_, err := f.database.ExecContext(t.Context(), `UPDATE worker_jobs SET workflow_run_id = ? WHERE id = ?`, runID, task.ID)
			testutil.FailErr(t, "bind run", err)
			testutil.FailErr(t, "stop", (&worker.RunStopService{Queue: f.engine.Queue, Tasks: f.engine.Tasks}).CancelWorkersByRunID(t.Context(), runID, "stop"))
		},
	}
	for name, stop := range stops {
		t.Run(name+"/materialized", func(t *testing.T) {
			f := newEngineFixture(t)
			task := f.claimMaterializedWorker()
			writeTreeFile(t, task.WorkspaceRoot, "app.txt", "edit\n")
			stop(t, f, task)
			assertChangesKept(t, f, task.ID)
		})
		t.Run(name+"/mounted", func(t *testing.T) {
			f := newEngineFixture(t)
			task := f.claimMountedWorker()
			mutate(t, f.liveView(task.WorkspaceRoot), "edit\n")
			stop(t, f, task)
			assertChangesKept(t, f, task.ID)
		})
	}
}

func TestAWorkerStoppedAtALimitKeepsItsChanges(t *testing.T) {
	f := newEngineFixture(t)
	f.bindWorkspace(mountedSelector())
	id, err := f.engine.Queue.Enqueue(t.Context(), api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, WorkspacePath: f.project, WorkspaceRootID: fixtureRootID,
		Scope:     &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}},
		AgentType: "implementer", Prompt: "Change app.txt", Brief: "Change app.txt",
	})
	testutil.FailErr(t, "enqueue", err)
	poller := worker.NewLocalWorkerPoller(f.engine.Queue, f.engine.Tasks, editingExecutor{edit: func(jobID string) {
		task, err := f.engine.Queue.Branches.ClaimWorkerBranch(t.Context(), jobID)
		if err != nil {
			t.Errorf("claim branch: %v", err)
			return
		}
		view, _ := adaptertest.LiveView(f.bound, jobID)
		if view == nil {
			t.Errorf("no view for %s", task.WorkspaceRoot)
			return
		}
		if _, err := view.Core.WriteFile(primaryPath, []byte("edit\n"), 0o644); err != nil {
			t.Errorf("edit: %v", err)
		}
	}}, worker.DefaultWorkersConfig(), ignoredOutcomes{})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- poller.Run(ctx) }()
	testutil.WaitFor(t, "the round to settle", func() bool {
		got, ok := f.engine.Tasks.Get(id)
		return ok && got.Status.IsTerminal()
	})
	cancel()
	<-done
	assertChangesKept(t, f, id)
}

// A stop that only the next host finishes ends the round as canceled and loses none of its changes,
// whoever asked and whether the first host was still there. A view that ended with its host has
// nothing left to publish, so its changes are in the recovery folder and the result says so. Its round
// ends as the next host starts, so no stop can follow.
func TestAStopFinishedAfterARestartKeepsTheChanges(t *testing.T) {
	const reason = "no longer needed"
	for _, by := range []workerrecords.StopRequester{workerrecords.StopByPerson, workerrecords.StopByCoordinator} {
		for name, c := range map[string]struct{ mounted, late bool }{
			"materialized, before": {}, "materialized, after": {late: true}, "mounted, before": {mounted: true},
		} {
			t.Run(string(by)+"/"+name, func(t *testing.T) {
				f := newEngineFixture(t)
				var task *api.WorkerTask
				if c.mounted {
					task = f.claimMountedWorker()
					mutate(t, f.liveView(task.WorkspaceRoot), "edit\n")
				} else {
					task = f.claimMaterializedWorker()
					writeTreeFile(t, task.WorkspaceRoot, "app.txt", "edit\n")
				}
				stop := func() {
					_, err := workerrecords.RecordStopTx(t.Context(), db.New(f.database), task.ID, workerrecords.NewStop(by, reason), timelayout.Format(time.Now().UTC()))
					testutil.FailErr(t, "stop", err)
				}
				if !c.late {
					stop()
				}
				engine := f.boot()
				testutil.FailErr(t, "startup recovery", engine.RecoverWorkerViews(t.Context()))
				if c.late {
					stop()
				}
				_, err := f.database.ExecContext(t.Context(), `UPDATE worker_jobs SET lease_expires_at = ? WHERE id = ?`,
					timelayout.Format(time.Now().Add(-time.Minute).UTC()), task.ID)
				testutil.FailErr(t, "expire claim", err)
				_, err = engine.Queue.RecoverExpiredClaims(t.Context())
				testutil.FailErr(t, "finish the stop", err)

				got, _ := engine.Tasks.Get(task.ID)
				if got.Status != api.WorkerStatusCanceled || got.Result == nil || strings.Count(got.Result.Summary, reason) != 1 {
					t.Fatalf("stopped worker = %+v result %+v", got, got.Result)
				}
				if !c.mounted {
					assertChangesKept(t, f, task.ID)
					return
				}
				assertNamesRecoveryFolder(t, got)
				if record := onlyRecord(t, engine, task.ID); !quarantineHolds(t, record.QuarantineDir, "edit\n") {
					t.Fatalf("record %+v", record)
				}
			})
		}
	}
}

// laneWorker runs the rounds of one worker, whose workspace outlives each of them.
type laneWorker struct {
	*engineFixture
	records  *workerrecords.Store
	coord    workerrecords.Actor
	workerID string
}

func newLaneWorker(t *testing.T) *laneWorker {
	t.Helper()
	f := newEngineFixture(t)
	f.bindWorkspace(mountedSelector())
	return f.newLaneWorker()
}

func (f *engineFixture) newLaneWorker() *laneWorker {
	f.t.Helper()
	t := f.t
	testdbseed.InsertSession(t, f.database, "coord", testdbseed.DefaultProjectID)
	now := timelayout.Format(time.Now().UTC())
	_, err := f.database.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('child', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'implementer', ?, ?, ?, 'coord', NULL)`, testdbseed.DefaultProjectID, now, now, now)
	testutil.FailErr(t, "insert child session", err)
	records := workerrecords.New(f.database)
	coord := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
	w, err := records.CreateWorker(t.Context(), coord, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{
		Name: "fixer", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child",
	})
	testutil.FailErr(t, "create worker", err)
	lane := &laneWorker{engineFixture: f, records: records, coord: coord, workerID: w.WorkerID}
	lane.useRecords(records)
	return lane
}

// useRecords gives the engine the records that say whose workspace a round runs in.
func (w *laneWorker) useRecords(records *workerrecords.Store) *worker.WorkerLanes {
	lanes := &worker.WorkerLanes{
		Lanes: workerlane.New(w.engine.Workspace, records), Records: records, State: workerlane.NewM14State(w.engine.Tasks), Checkpoints: w.engine.Recovery,
	}
	w.engine.Queue.Branches.SetWorkerLanes(lanes)
	return lanes
}

func (w *laneWorker) startRound(jobID, instruction string) *api.WorkerTask {
	w.t.Helper()
	ctx := w.t.Context()
	_, err := w.engine.Queue.Enqueue(ctx, api.WorkerTask{
		ID: jobID, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
		WorkspacePath: w.project, WorkspaceRootID: fixtureRootID, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
		AgentType: "implementer", Prompt: jobID, Brief: jobID,
	})
	testutil.FailErr(w.t, "enqueue "+jobID, err)
	_, err = w.records.AdmitRound(ctx, w.coord, workerrecords.Op{ID: "admit-" + jobID}, w.workerID, workerrecords.RoundSpec{
		JobID: jobID, ExecutionTarget: "local", Instruction: instruction,
	})
	testutil.FailErr(w.t, "admit "+jobID, err)
	claimed, err := w.engine.Queue.ClaimNext(ctx, worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(w.t, "claim "+jobID, err)
	if claimed == nil || claimed.ID != jobID {
		w.t.Fatalf("claimed %+v, want %s", claimed, jobID)
	}
	branch, err := w.engine.Queue.Branches.ClaimWorkerBranch(ctx, jobID)
	testutil.FailErr(w.t, "claim branch "+jobID, err)
	return branch
}

func (w *laneWorker) stop(jobID string) *api.WorkerTask {
	w.t.Helper()
	testutil.FailErr(w.t, "stop "+jobID, w.engine.Queue.Cancel(w.t.Context(), jobID, nil))
	testutil.FailErr(w.t, "deliver "+jobID, w.engine.Queue.MarkOutcomeDelivered(w.t.Context(), jobID))
	got, _ := w.engine.Tasks.Get(jobID)
	return got
}

func (w *laneWorker) content(task *api.WorkerTask) string {
	w.t.Helper()
	raw, err := w.liveView(task.WorkspaceRoot).Core.ReadFile(primaryPath)
	testutil.FailErr(w.t, "read the round's workspace", err)
	return string(raw)
}

// An instruction that starts a stopped worker again goes on with the changes the stopped round kept,
// and each stopped round reports its own.
func TestARoundAfterAStopGoesOnWithTheKeptChanges(t *testing.T) {
	w := newLaneWorker(t)
	first := w.startRound("job-1", "")
	mutate(t, w.liveView(first.WorkspaceRoot), "first\n")
	if got := w.stop("job-1"); got.MergeStatus != api.WorkerMergeStatusPending {
		t.Fatalf("first round = %+v", got)
	}

	second := w.startRound("job-2", "go on")
	if got := w.content(second); got != "first\n" {
		t.Fatalf("second round starts with %q", got)
	}
	if got := w.stop("job-2"); len(got.Result.ChangeReport.ChangedPaths) != 0 {
		t.Fatalf("a round that changed nothing reports %+v", got.Result.ChangeReport)
	}

	third := w.startRound("job-3", "go on")
	mutate(t, w.liveView(third.WorkspaceRoot), "third\n")
	if got := w.stop("job-3"); !slices.Equal(got.Result.ChangeReport.ChangedPaths, []string{"app.txt"}) {
		t.Fatalf("third round reports %+v", got.Result.ChangeReport)
	}
	if got := w.content(w.startRound("job-4", "go on")); got != "third\n" {
		t.Fatalf("fourth round starts with %q", got)
	}
}

// A first round stopped before it changed anything leaves no checkpoint to return to, so the next
// round gets a new workspace.
func TestARoundAfterAnEmptyFirstStopGetsAWorkspace(t *testing.T) {
	w := newLaneWorker(t)
	w.startRound("job-1", "")
	w.stop("job-1")
	if got := w.content(w.startRound("job-2", "go on")); got != "trunk\n" {
		t.Fatalf("second round starts with %q", got)
	}
}

// A stop whose result could not be recorded is retried after its view is gone, and still finds the
// checkpoint its first attempt published.
func TestARetriedStopKeepsThePublishedChanges(t *testing.T) {
	f := newEngineFixture(t)
	task := f.claimMountedWorker()
	mutate(t, f.liveView(task.WorkspaceRoot), "edit\n")
	_, err := f.database.ExecContext(t.Context(), `CREATE TRIGGER refuse_result BEFORE INSERT ON worker_results BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	testutil.FailErr(t, "refuse results", err)
	if err := f.engine.Queue.Cancel(t.Context(), task.ID, nil); err == nil {
		t.Fatal("the stop was recorded without its result")
	}
	if _, err := os.Stat(filepath.Dir(task.WorkspaceRoot)); err != nil {
		t.Fatalf("branch directory: %v", err)
	}
	_, err = f.database.ExecContext(t.Context(), `DROP TRIGGER refuse_result`)
	testutil.FailErr(t, "accept results", err)
	testutil.FailErr(t, "retry", f.engine.Queue.Cancel(t.Context(), task.ID, nil))
	assertChangesKept(t, f, task.ID)
}

// A result names the workspace for as long as that alone holds the round's changes, and never one that
// is gone.
func TestAResultNamesAWorkspaceOnlyWhileItAloneHoldsTheChanges(t *testing.T) {
	inWorkspace := func(t *testing.T, w *laneWorker, root, jobID string) (name string, recovered bool) {
		t.Helper()
		got, _ := w.engine.Tasks.Get(jobID)
		if got.Result == nil || got.Result.ChangeReport == nil {
			t.Fatalf("%s ended without a report: %+v", jobID, got)
		}
		for _, text := range []string{got.Result.UnsavedChanges, got.Result.Summary, got.Error} {
			if strings.Contains(text, root) && got.Result.ChangeReport.ChangesInWorkspace == "" {
				t.Fatalf("%s names a workspace that does not hold its changes: %q", jobID, text)
			}
		}
		if unsaved := got.Result.ChangeReport.ChangesInWorkspace != "" || got.Result.ChangeReport.ChangesInRecoveryFolder; unsaved != (got.Result.UnsavedChanges != "") {
			t.Fatalf("%s: changes outside results %v, text %q", jobID, unsaved, got.Result.UnsavedChanges)
		}
		return got.Result.ChangeReport.ChangesInWorkspace, got.Result.ChangeReport.ChangesInRecoveryFolder
	}
	for name, c := range map[string]struct {
		end       func(t *testing.T, w *laneWorker, root string, reopen func())
		stays     bool
		recovered bool
	}{
		"nothing happens": {end: func(*testing.T, *laneWorker, string, func()) {}, stays: true},
		"next round stopped before its own changes can be saved": {end: func(t *testing.T, w *laneWorker, root string, reopen func()) {
			reopen()
			second := w.startRound("job-2", "go on")
			writeTreeFile(t, second.WorkspaceRoot, "app.txt", "second round\n")
			w.closeStore()
			w.stop("job-2")
			if got, _ := inWorkspace(t, w, root, "job-2"); got == "" {
				t.Fatal("the second round does not name the workspace")
			}
		}},
		"next round delivers": {end: func(t *testing.T, w *laneWorker, _ string, reopen func()) {
			reopen()
			_, err := w.engine.Queue.Complete(t.Context(), w.startRound("job-2", "go on"), api.WorkerResult{Status: "complete", Summary: "done"})
			testutil.FailErr(t, "finish the next round", err)
		}},
		"next round stopped": {end: func(t *testing.T, w *laneWorker, _ string, reopen func()) {
			reopen()
			w.startRound("job-2", "go on")
			w.stop("job-2")
		}},
		"worker closed": {recovered: true, end: func(t *testing.T, w *laneWorker, root string, reopen func()) {
			reopen()
			_, err := w.database.ExecContext(t.Context(), `UPDATE workers SET closed_at = created_at, closed_reason = 'done'`)
			testutil.FailErr(t, "close the worker", err)
			w.reconcile()
			if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the workspace of the closed worker stays: %v", err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newEngineFixture(t)
			f.bindWorkspace(materializedSelector())
			w := f.newLaneWorker()
			root := w.startRound("job-1", "").WorkspaceRoot
			writeTreeFile(t, root, "app.txt", "first round\n")
			reopen := f.closeStore()
			f.engine.Queue.SetFailureRenderer(&unsavedNotices{})
			w.stop("job-1")
			if got, _ := inWorkspace(t, w, root, "job-1"); got != filepath.Base(root) {
				t.Fatalf("the stopped round names %q, want %q", got, filepath.Base(root))
			}

			c.end(t, w, root, reopen)

			got, recovered := inWorkspace(t, w, root, "job-1")
			if (got != "") != c.stays || recovered != c.recovered {
				t.Fatalf("the first round names workspace %q, recovery folder %v", got, recovered)
			}
		})
	}
}

func assertNamesRecoveryFolder(t *testing.T, task *api.WorkerTask) {
	t.Helper()
	if task.Result == nil || task.Result.ChangeReport == nil || !task.Result.ChangeReport.ChangesInRecoveryFolder ||
		!slices.Contains(task.Result.ChangeReport.ChangedPaths, "app.txt") {
		t.Fatalf("the result does not say where the changes are: %+v", task.Result)
	}
}

// A lane has the name of its worker and not of the job in it, and its round still ends when its view
// was lost.
func TestARestartEndsTheRoundOfALostLane(t *testing.T) {
	w := newLaneWorker(t)
	task := w.startRound("job-1", "")
	mutate(t, w.liveView(task.WorkspaceRoot), "edit\n")
	// A previous job with the folder's name cannot hide its current owner.
	_, err := w.database.ExecContext(t.Context(), `INSERT INTO worker_jobs
		(id, project_id, agent_type, status, prompt, brief, created_at)
		VALUES (?, ?, 'implementer', 'complete', 'p', 'b', '2026-01-01T00:00:00Z')`,
		filepath.Base(task.WorkspaceRoot), testdbseed.DefaultProjectID)
	testutil.FailErr(t, "prior job", err)
	engine := w.boot()
	w.useRecords(w.records)
	testutil.FailErr(t, "startup recovery", engine.RecoverWorkerViews(t.Context()))
	got, _ := engine.Tasks.Get("job-1")
	if got.Status != api.WorkerStatusFailed {
		t.Fatalf("round after recovery = %+v", got)
	}
	assertNamesRecoveryFolder(t, got)
}

// A failed round whose first end was not recorded still has its changes at the next one: a checkpoint
// takes them if it can, and the recovery folder if not.
func TestARetriedFailureKeepsWhatItsFirstEndCouldNotPublish(t *testing.T) {
	for name, publishes := range map[string]bool{"published at last": true, "never published": false} {
		t.Run(name, func(t *testing.T) {
			f := newEngineFixture(t)
			task := f.claimMountedWorker()
			f.giveParentSession(task)
			mutate(t, f.liveView(task.WorkspaceRoot), "edit\n")
			_, err := f.database.ExecContext(t.Context(), `CREATE TRIGGER refuse_result BEFORE INSERT ON worker_results BEGIN SELECT RAISE(ABORT, 'refused'); END`)
			testutil.FailErr(t, "refuse results", err)
			reopen := f.closeStore()
			if _, err := f.engine.Queue.Fail(t.Context(), task, errors.New("provider failed")); err == nil {
				t.Fatal("the failure was recorded without its result")
			}
			_, err = f.database.ExecContext(t.Context(), `DROP TRIGGER refuse_result`)
			testutil.FailErr(t, "accept results", err)
			if publishes {
				reopen()
			}
			won, err := f.engine.Queue.Fail(t.Context(), task, errors.New("provider failed"))
			reopen()
			if err != nil || !won {
				t.Fatalf("retry: won=%t err=%v", won, err)
			}
			got, _ := f.engine.Tasks.Get(task.ID)
			if !publishes {
				assertNamesRecoveryFolder(t, got)
				return
			}
			_, manifest, ok, err := session.OpenTaskCheckpointStore(t.Context(), got, "")
			testutil.FailErr(t, "open the round's checkpoint", err)
			if !ok || got.MergeStatus != api.WorkerMergeStatusPending || len(manifest.Entries) != 1 || manifest.Entries[0].Path.Rel != "app.txt" {
				t.Fatalf("the round with merge status %q has checkpoint %+v", got.MergeStatus, manifest)
			}
		})
	}
}

// giveParentSession lets the job have a result: only one with a parent session has any.
func (f *engineFixture) giveParentSession(task *api.WorkerTask) {
	f.t.Helper()
	testdbseed.InsertSession(f.t, f.database, "coord", testdbseed.DefaultProjectID)
	_, err := f.database.ExecContext(f.t.Context(), `UPDATE worker_jobs SET parent_session_id = 'coord' WHERE id = ?`, task.ID)
	testutil.FailErr(f.t, "give the job a parent session", err)
}

// An attempt that lost its claim leaves the workspace to the attempt that replaced it.
func TestAStaleAttemptLeavesTheWorkspaceOfItsReplacement(t *testing.T) {
	f := newEngineFixture(t)
	stale := f.claimMaterializedWorker()
	writeTreeFile(t, stale.WorkspaceRoot, "app.txt", "edit\n")
	f.closeStore()
	retried, err := f.engine.Queue.Retry(t.Context(), stale, errors.New("claim lost"))
	if err != nil || !retried {
		t.Fatalf("retry: %t %v", retried, err)
	}
	_, err = f.database.ExecContext(t.Context(), `UPDATE worker_jobs SET failure_json = NULL WHERE id = ?`, stale.ID)
	testutil.FailErr(t, "make the job due", err)
	current, err := f.engine.Queue.ClaimNext(t.Context(), worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "next", ExecutionTarget: api.ExecutionTargetLocal})
	if err != nil || current == nil || current.ID != stale.ID {
		t.Fatalf("claim: %+v %v", current, err)
	}

	won, err := f.engine.Queue.Fail(t.Context(), stale, errors.New("late failure"))
	if err != nil || won {
		t.Fatalf("stale failure: won=%t err=%v", won, err)
	}
	if raw, err := os.ReadFile(filepath.Join(stale.WorkspaceRoot, "app.txt")); err != nil || string(raw) != "edit\n" {
		t.Fatalf("workspace of the running attempt: %q %v", raw, err)
	}
	if records, err := f.engine.Recovery.ListInterruptedRecords(stale.ID); err != nil || len(records) != 0 {
		t.Fatalf("work was moved away: %+v err=%v", records, err)
	}
}

// A failed round whose changes could not be published says so while its lane keeps them.
func TestAFailedRoundReportsWhatStaysUnpublished(t *testing.T) {
	w := newKeptWorker(t, workspaceKind{name: "copied"})
	task := w.startRound()
	reopen := w.closeStore()
	_, err := w.engine.Queue.Fail(t.Context(), task, errors.New("provider failed"))
	reopen()
	testutil.FailErr(t, "fail", err)
	got, _ := w.engine.Tasks.Get(task.ID)
	if got.Result == nil || got.Result.ChangeReport == nil || !got.Result.ChangeReport.WorkspaceDirty ||
		!slices.Contains(got.Result.ChangeReport.ChangedPaths, task.ID+".txt") {
		t.Fatalf("result of the failed round = %+v", got.Result)
	}
}

// A failed mounted round that wrote no recovery record must not claim its
// changes are in the recovery folder.
func TestFailedMountedRoundWithoutRecoveryRecordDoesNotClaimRecoveryFolder(t *testing.T) {
	f := newEngineFixture(t)
	task := f.claimMountedWorker()
	f.giveParentSession(task)
	reopen := f.closeStore()
	_, err := f.engine.Queue.Fail(t.Context(), task, errors.New("provider failed"))
	reopen()
	testutil.FailErr(t, "fail mounted round", err)
	records, err := f.engine.Recovery.ListInterruptedRecords(task.ID)
	testutil.FailErr(t, "list recovery records", err)
	if len(records) != 0 {
		t.Fatalf("expected no recovery records, got %+v", records)
	}
	got, _ := f.engine.Tasks.Get(task.ID)
	if got.Result != nil && got.Result.ChangeReport != nil && got.Result.ChangeReport.ChangesInRecoveryFolder {
		t.Fatalf("failed mounted round without a recovery record claimed recovery folder: %+v", got.Result.ChangeReport)
	}
}

// When a stopped second round settles without inspection, the first round's
// checkpoint must not be offered as the second round's result.
func TestEarlierCheckpointIsNotOfferedAsStoppedSecondRoundResult(t *testing.T) {
	f := newEngineFixture(t)
	f.bindWorkspace(materializedSelector())
	w := f.newLaneWorker()
	first := w.startRound("job-1", "")
	writeTreeFile(t, first.WorkspaceRoot, "app.txt", "first round\n")
	w.stop("job-1")

	second := w.startRound("job-2", "go on")
	writeTreeFile(t, second.WorkspaceRoot, "second.txt", "second round edit\n")
	// Release the space reserve so FinishCanceled skips optional inspection and
	// runs the uninspected branch-checkpoint path.
	if !f.engine.Workspace.ReleaseSpaceReserve() {
		t.Fatal("expected space reserve to be available")
	}
	w.stop("job-2")

	got, _ := f.engine.Tasks.Get("job-2")
	if got.MergeStatus == api.WorkerMergeStatusPending {
		t.Fatalf("stopped second round offered first round's checkpoint as pending: %+v", got)
	}
	if got.Result == nil || got.Result.ChangeReport == nil || !got.Result.ChangeReport.ChangesInRecoveryFolder {
		t.Fatalf("stopped second round did not report recovery folder for its own changes: %+v", got.Result)
	}
}

// Two rounds share a folder, so what a crash leaves in it must name the round that worked there.
func TestTheFolderNamesTheRoundThatEnteredIt(t *testing.T) {
	f := newEngineFixture(t)
	f.bindWorkspace(materializedSelector())
	w := f.newLaneWorker()
	for i, jobID := range []string{"job-1", "job-2"} {
		root := w.startRound(jobID, []string{"", "go on"}[i]).WorkspaceRoot
		journal, err := f.engine.Recovery.LoadWorkerJournal(workspace.BranchName(root))
		testutil.FailErr(t, "read the folder's journal", err)
		if journal.ActiveRoundID != recovery.RoundID(jobID) {
			t.Fatalf("folder of %s names round %q", jobID, journal.ActiveRoundID)
		}
		w.stop(jobID)
	}
}

// A file written into a closed worker's folder between the end of its round and
// reconciliation is moved into the recovery folder in the same exclusive step
// that removes the folder.
func TestClosedWorkerFolderChangesWrittenBeforeReconcileMoveToRecovery(t *testing.T) {
	f := newEngineFixture(t)
	f.bindWorkspace(materializedSelector())
	w := f.newLaneWorker()
	root := w.startRound("job-1", "").WorkspaceRoot
	writeTreeFile(t, root, "app.txt", "first round\n")
	reopen := f.closeStore()
	w.stop("job-1")
	reopen()

	_, err := w.database.ExecContext(t.Context(), `UPDATE workers SET closed_at = created_at, closed_reason = 'done'`)
	testutil.FailErr(t, "close the worker", err)
	writeTreeFile(t, root, "late.txt", "written before reconcile\n")
	w.reconcile()

	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("closed worker folder stayed after reconcile: %v", err)
	}
	records, err := f.engine.Recovery.ListInterruptedRecordsForRound(recovery.WorkspaceID(workspace.BranchName(root)), "job-1")
	testutil.FailErr(t, "list recovery records", err)
	if len(records) == 0 {
		t.Fatal("expected a recovery record for closed worker folder")
	}
	rec := records[len(records)-1]
	raw, err := os.ReadFile(filepath.Join(rec.QuarantineDir, "whole-tree", "late.txt"))
	if err != nil {
		raw, err = os.ReadFile(filepath.Join(rec.QuarantineDir, "changed", fixtureRootID, "late.txt"))
	}
	testutil.FailErr(t, "read late file from recovery folder", err)
	if string(raw) != "written before reconcile\n" {
		t.Fatalf("recovered late.txt = %q, want %q", raw, "written before reconcile\n")
	}
}
