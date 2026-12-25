package workerruntime

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/branchretention"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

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
	_, err := workerrecords.New(f.database).SetChange(f.t.Context(), workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}, workerrecords.Op{ID: "shelve"}, result,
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
			_, err := w.records.Close(f.t.Context(), w.coord, workerrecords.Op{ID: "close"}, w.workerID, "done")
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
			if present, err := workspace.BranchTreePresent(round.WorkspaceRoot); err != nil || present {
				t.Fatalf("the workspace still takes up space: %v", err)
			}
			f.openProject()
			if got := f.land(lanes, round); got != edit {
				t.Fatalf("landed %q", got)
			}
		})
	}
}
