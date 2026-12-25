package workerruntime

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/branchretention"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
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

// laneWorker runs the rounds of one worker, whose workspace outlives each of them.
type laneWorker struct {
	*engineFixture
	records  *workerrecords.Store
	lanes    *worker.WorkerLanes
	workerID string
}

var laneCoordinator = workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}

func (f *engineFixture) newLaneWorker() *laneWorker {
	f.t.Helper()
	ctx := f.t.Context()
	testdbseed.InsertSession(f.t, f.database, "coord", testdbseed.DefaultProjectID)
	now := timelayout.Format(time.Now().UTC())
	_, err := f.database.ExecContext(ctx, `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('child', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'implementer', ?, ?, ?, 'coord', NULL)`, testdbseed.DefaultProjectID, now, now, now)
	testutil.FailErr(f.t, "insert child session", err)
	records := workerrecords.New(f.database)
	f.engine.LaneRoots = records.OpenLaneRoots
	lanes := &worker.WorkerLanes{
		Lanes: workerlane.New(f.engine.Workspace, records), Records: records, State: workerlane.NewM14State(f.engine.Queue),
	}
	f.engine.Queue.Branches.SetWorkerLanes(lanes)
	session.SetRoundCheckpoints(func(jobID string) (string, bool) {
		round, ok, err := records.RoundByJob(ctx, jobID)
		return round.CheckpointID, err == nil && ok && round.SettledAt != ""
	})
	f.t.Cleanup(func() { session.SetRoundCheckpoints(nil) })
	w, err := records.CreateWorker(ctx, laneCoordinator, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{
		Name: "fixer", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child",
	})
	testutil.FailErr(f.t, "create worker", err)
	return &laneWorker{engineFixture: f, records: records, lanes: lanes, workerID: w.WorkerID}
}

func (w *laneWorker) startRound(jobID string) *api.WorkerTask {
	w.t.Helper()
	ctx := w.t.Context()
	_, err := w.engine.Queue.Enqueue(ctx, api.WorkerTask{
		ID: jobID, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
		WorkspacePath: w.project, WorkspaceRootID: fixtureRootID, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
		AgentType: "implementer", Prompt: jobID, Brief: jobID,
	})
	testutil.FailErr(w.t, "enqueue "+jobID, err)
	_, err = w.records.AdmitRound(ctx, laneCoordinator, workerrecords.Op{ID: "admit-" + jobID}, w.workerID, workerrecords.RoundSpec{
		JobID: jobID, ExecutionTarget: "local",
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

func (f *engineFixture) merges(lanes *worker.WorkerLanes) *worker.MergeService {
	return &worker.MergeService{
		Queue: f.engine.Queue, Branches: f.engine.Queue.Branches, Store: f.engine.Promotions,
		Workspace: f.engine.Workspace, Lanes: lanes, DataDir: f.dataRoot,
	}
}

// land applies the round's changes to the project and reports what app.txt then holds.
func (f *engineFixture) land(lanes *worker.WorkerLanes, round *api.WorkerTask) string {
	f.t.Helper()
	landed, err := f.merges(lanes).PromoteOverlay(f.t.Context(), round.ParentSessionID, round.ID, api.PromoteOverlayInput{})
	testutil.FailErr(f.t, "land the round's changes", err)
	if landed.Status != api.WorkerMergeStatusMerged {
		f.t.Fatalf("landing = %+v", landed)
	}
	got, err := os.ReadFile(filepath.Join(f.project, "app.txt"))
	testutil.FailErr(f.t, "read the project", err)
	return string(got)
}

func (f *engineFixture) openProject() {
	f.t.Helper()
	_, err := f.engine.ReconcileWorkerSandboxes(f.t.Context(), []string{f.project})
	testutil.FailErr(f.t, "clean up when the project opens", err)
}

// opensWith opens the project and requires that it keeps the round's workspace, or drops it. A
// workspace whose folder was cleared is kept as its record.
func (f *engineFixture) opensWith(round *api.WorkerTask, kept bool) {
	f.t.Helper()
	f.openProject()
	record := enginepaths.MetaDirForBranchRoot(round.WorkspaceRoot)
	if _, err := os.Lstat(record); (err == nil) != kept {
		f.t.Fatalf("workspace kept = %t, want %t: %v", err == nil, kept, err)
	}
	if _, err := os.Lstat(round.WorkspaceRoot); !kept && !os.IsNotExist(err) {
		f.t.Fatalf("the folder is left after the decision: %v", err)
	}
}

// shelve sets the round's result aside, which decides nothing about its changes.
func (f *engineFixture) shelve(round *api.WorkerTask) {
	f.t.Helper()
	var result string
	testutil.FailErr(f.t, "find the result", f.database.QueryRowContext(f.t.Context(),
		`SELECT id FROM worker_results WHERE worker_job_id = ?`, round.ID).Scan(&result))
	_, err := workerrecords.New(f.database).SetChange(f.t.Context(), laneCoordinator, workerrecords.Op{ID: "shelve"}, result,
		workerrecords.Change{State: workerrecords.ChangeShelved, ShelveReason: "later"})
	testutil.FailErr(f.t, "shelve", err)
}

// The changes of a failed round wait for a decision like those of a finished one: opening the
// project leaves them, wherever the worker has moved since, and the decision releases the workspace.
func TestUndecidedChangesOutliveOpeningTheProject(t *testing.T) {
	const edit = "undecided edit\n"
	endings := map[string]func(*worker.SQLQueue, *api.WorkerTask) error{
		"failed": func(q *worker.SQLQueue, round *api.WorkerTask) error {
			_, err := q.Fail(t.Context(), round, errors.New("provider failed"))
			return err
		},
		"finished": func(q *worker.SQLQueue, round *api.WorkerTask) error {
			_, err := q.Complete(t.Context(), round, api.WorkerResult{Status: "complete", Summary: "done"})
			return err
		},
	}
	end := func(f *engineFixture, ending string, round *api.WorkerTask) {
		writeTreeFile(f.t, round.WorkspaceRoot, "app.txt", edit)
		testutil.FailErr(f.t, "end the round", endings[ending](f.engine.Queue, round))
	}
	workspaces := map[string]func(*engineFixture, string) (*api.WorkerTask, *worker.WorkerLanes){
		"the round's own": func(f *engineFixture, ending string) (*api.WorkerTask, *worker.WorkerLanes) {
			round := f.claimMaterializedWorker()
			end(f, ending, round)
			return round, nil
		},
		"one its worker left": func(f *engineFixture, ending string) (*api.WorkerTask, *worker.WorkerLanes) {
			w := f.newLaneWorker()
			round := w.startRound("job-1")
			end(f, ending, round)
			next := w.startRound("job-2")
			writeTreeFile(f.t, next.WorkspaceRoot, "app.txt", "rejected edit\n")
			testutil.FailErr(f.t, "finish the next round", endings["finished"](f.engine.Queue, next))
			_, err := f.merges(w.lanes).RejectOverlay(f.t.Context(), "coord", next.ID, "wrong approach")
			testutil.FailErr(f.t, "reject the next round", err)
			moved := w.startRound("job-3")
			if moved.WorkspaceRoot == round.WorkspaceRoot {
				f.t.Fatal("the worker did not move to another workspace")
			}
			testutil.FailErr(f.t, "end the last round", endings["failed"](f.engine.Queue, moved))
			return round, w.lanes
		},
		"a closed worker's": func(f *engineFixture, ending string) (*api.WorkerTask, *worker.WorkerLanes) {
			w := f.newLaneWorker()
			round := w.startRound("job-1")
			end(f, ending, round)
			_, err := w.records.Close(f.t.Context(), laneCoordinator, workerrecords.Op{ID: "close"}, w.workerID, "done")
			testutil.FailErr(f.t, "close the worker", err)
			return round, w.lanes
		},
	}
	decisions := map[string]func(*engineFixture, *worker.WorkerLanes, *api.WorkerTask){
		"landed": func(f *engineFixture, lanes *worker.WorkerLanes, round *api.WorkerTask) {
			if got := f.land(lanes, round); got != edit {
				f.t.Fatalf("landed %q", got)
			}
		},
		"rejected": func(f *engineFixture, lanes *worker.WorkerLanes, round *api.WorkerTask) {
			_, err := f.merges(lanes).RejectOverlay(f.t.Context(), round.ParentSessionID, round.ID, "not wanted")
			testutil.FailErr(f.t, "reject", err)
		},
	}
	for ending := range endings {
		for name, leave := range workspaces {
			for decision, decide := range decisions {
				t.Run(ending+" in "+name+", then "+decision, func(t *testing.T) {
					f := newEngineFixture(t)
					f.bindWorkspace(adapter.NewSelector("", nil, nil, adapter.NewEagerCopyAdapter()))
					round, lanes := leave(f, ending)

					f.opensWith(round, true)
					decide(f, lanes, round)
					f.opensWith(round, false)
				})
			}
		}
		t.Run(ending+" in one its worker left, shelved, then landed", func(t *testing.T) {
			f := newEngineFixture(t)
			f.bindWorkspace(adapter.NewSelector("", nil, nil, adapter.NewEagerCopyAdapter()))
			round, lanes := workspaces["one its worker left"](f, ending)
			f.shelve(round)
			f.opensWith(round, true)
			decisions["landed"](f, lanes, round)
			f.opensWith(round, false)
		})
		t.Run(ending+" gives up its space and is rebuilt", func(t *testing.T) {
			f := newEngineFixture(t)
			round, lanes := workspaces["the round's own"](f, ending)
			_, err := branchretention.ReclaimSealed(t.Context(), f.engine.BranchRetentionDeps())
			testutil.FailErr(t, "reclaim", err)
			if workspace.BranchTreePresent(round.WorkspaceRoot) {
				t.Fatal("the workspace still takes up space")
			}
			f.openProject()
			if got := f.land(lanes, round); got != edit {
				t.Fatalf("landed %q", got)
			}
		})
	}
}
