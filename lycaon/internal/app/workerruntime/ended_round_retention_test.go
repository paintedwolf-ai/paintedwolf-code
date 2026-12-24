package workerruntime

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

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
	testdbseed.InsertSession(t, f.database, "coord", testdbseed.DefaultProjectID)
	now := timelayout.Format(time.Now().UTC())
	_, err := f.database.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('child', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'implementer', ?, ?, ?, 'coord', NULL)`, testdbseed.DefaultProjectID, now, now, now)
	testutil.FailErr(t, "insert child session", err)
	records := workerrecords.New(f.database)
	f.engine.Queue.Branches.SetWorkerLanes(&worker.WorkerLanes{
		Lanes: workerlane.New(f.engine.Workspace, records), Records: records, State: workerlane.NewM14State(f.engine.Queue),
	})
	coord := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
	w, err := records.CreateWorker(t.Context(), coord, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{
		Name: "fixer", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child",
	})
	testutil.FailErr(t, "create worker", err)
	return &laneWorker{engineFixture: f, records: records, coord: coord, workerID: w.WorkerID}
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
	_, err = w.records.AdmitRound(ctx, w.coord, workerrecords.Op{ID: "admit-" + jobID}, w.workerID, workerrecords.RoundSpec{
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

// loseRecords makes every read of the worker records fail and returns the way back.
func (w *laneWorker) loseRecords() (restore func()) {
	w.t.Helper()
	closed := testdbfixture.Open(w.t, "records.db")
	testutil.FailErr(w.t, "close the records", closed.Close())
	use := func(records *workerrecords.Store) {
		w.engine.Queue.Branches.SetWorkerLanes(&worker.WorkerLanes{
			Lanes: workerlane.New(w.engine.Workspace, records), Records: records, State: workerlane.NewM14State(w.engine.Queue),
		})
	}
	use(workerrecords.New(closed))
	return func() { use(w.records) }
}

// Records that cannot be read do not say that a workspace belongs to no worker, so a stop then
// leaves it in place and is not recorded.
func TestAnUnreadableRecordDoesNotDeleteAWorkersWorkspace(t *testing.T) {
	w := newLaneWorker(t)
	round := w.startRound("job-1")
	mutate(t, w.liveView(round.WorkspaceRoot), "first\n")

	restore := w.loseRecords()
	stopErr := w.engine.Queue.Cancel(t.Context(), round.ID, nil)
	restore()
	_, err := os.Lstat(round.WorkspaceRoot)
	testutil.FailErr(t, "find the workspace after a stop with unreadable records", err)
	if stopErr == nil {
		t.Fatal("the stop was recorded without knowing whose workspace it releases")
	}

	testutil.FailErr(t, "stop again", w.engine.Queue.Cancel(t.Context(), round.ID, nil))
	_, err = os.Lstat(round.WorkspaceRoot)
	testutil.FailErr(t, "find the workspace after the stop", err)
	if got, _ := w.engine.Queue.Get(round.ID); got.Status != api.WorkerStatusCanceled {
		t.Fatalf("the stopped round is %s", got.Status)
	}
}

func TestAReviewerWhoseRecordCannotBeReadDoesNotRunInCurrentSource(t *testing.T) {
	w := newLaneWorker(t)
	id, err := w.engine.Queue.Enqueue(t.Context(), api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", WorkspacePath: w.project, WorkspaceRootID: fixtureRootID,
		Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, AgentType: "reviewer", Prompt: "Review", Brief: "Review",
	})
	testutil.FailErr(t, "enqueue", err)
	restore := w.loseRecords()
	if task, err := w.engine.Queue.Branches.ClaimWorkerBranch(t.Context(), id); err == nil {
		t.Fatalf("the round was given %q", task.WorkspaceRoot)
	}
	restore()
	_, err = w.engine.Queue.Branches.ClaimWorkerBranch(t.Context(), id)
	testutil.FailErr(t, "claim with readable records", err)
}

// failableQueue gives the engine a queue whose job reads can be made to fail once.
func (f *engineFixture) failableQueue() *testdbfixture.FailOnce {
	database := &testdbfixture.FailOnce{Handle: f.database}
	f.engine.Queue = worker.NewSQLServices(database, 0).Queue
	f.engine.Queue.Branches.SetBaselineStore(sourceledger.New(f.database, filepath.Join(f.dataRoot, "source-content"), sourceledger.Timing{}).Baselines)
	return database
}

// keptChange reads a file the worker changed from its workspace or from the recovery folder.
func (f *engineFixture) keptChange(task *api.WorkerTask, rel string) string {
	f.t.Helper()
	raw, err := os.ReadFile(filepath.Join(task.WorkspaceRoot, rel))
	if errors.Is(err, os.ErrNotExist) {
		records, listErr := f.engine.Recovery.ListInterruptedRecords(task.ID)
		testutil.FailErr(f.t, "list the recovery folder", listErr)
		if len(records) == 0 {
			f.t.Fatal("the worker's changes are gone: its workspace was deleted and the recovery folder has nothing")
		}
		return retainedFile(f.t, onlyRecord(f.t, f.engine, task.ID), rel)
	}
	testutil.FailErr(f.t, "read the workspace", err)
	return string(raw)
}

// Whichever read of its job fails while a round ends, the round's changes are kept, also when no
// checkpoint can hold them.
func TestARoundsChangesSurviveAFailedReadOfItsJob(t *testing.T) {
	const edit = "unpromoted edit\n"
	stop := func(t *testing.T, q *worker.SQLQueue, claimed *api.WorkerTask) error {
		return q.Cancel(t.Context(), claimed.ID, nil)
	}
	for name, c := range map[string]struct {
		end          func(*testing.T, *worker.SQLQueue, *api.WorkerTask) error
		noCheckpoint bool
		want         api.WorkerStatus
	}{
		"finished": {want: api.WorkerStatusComplete, end: func(t *testing.T, q *worker.SQLQueue, claimed *api.WorkerTask) error {
			_, err := q.Complete(t.Context(), claimed, api.WorkerResult{Status: "complete", Summary: "done"})
			return err
		}},
		"failed": {want: api.WorkerStatusFailed, end: func(t *testing.T, q *worker.SQLQueue, claimed *api.WorkerTask) error {
			_, err := q.Fail(t.Context(), claimed, errors.New("provider failed"))
			return err
		}},
		"stopped":                      {want: api.WorkerStatusCanceled, end: stop},
		"stopped without a checkpoint": {want: api.WorkerStatusCanceled, end: stop, noCheckpoint: true},
	} {
		t.Run(name, func(t *testing.T) {
			for nth, fired := 1, true; fired; nth++ {
				t.Run(fmt.Sprintf("read %d", nth), func(t *testing.T) {
					f := newEngineFixture(t)
					if c.noCheckpoint {
						f.faults = func(phase recovery.TransitionPhase, _ string) error {
							if phase == recovery.PhasePublication {
								return errors.New("the checkpoint cannot be published")
							}
							return nil
						}
						f.boot()
					}
					database := f.failableQueue()
					defer func() { fired = database.Fired() }()
					task := f.claimMaterializedWorker()
					writeTreeFile(t, task.WorkspaceRoot, "app.txt", edit)
					// The round was claimed before it had a workspace.
					claimed := *task
					claimed.WorkspaceRoot = ""

					var err error
					database.During("FROM worker_jobs", nth, func() { err = c.end(t, f.engine.Queue, &claimed) })
					if got := f.keptChange(task, "app.txt"); got != edit {
						t.Fatalf("kept %q", got)
					}
					if err != nil {
						testutil.FailErr(t, "end the round again", c.end(t, f.engine.Queue, &claimed))
					}
					got, _ := f.engine.Queue.Get(task.ID)
					if got.Status != c.want {
						t.Fatalf("round ended as %s, want %s", got.Status, c.want)
					}
					if kept := f.keptChange(task, "app.txt"); kept != edit {
						t.Fatalf("kept %q", kept)
					}
					// Nothing names an ended round's workspace unless its result is pending.
					if _, err := os.Lstat(task.WorkspaceRoot); err == nil && got.MergeStatus != api.WorkerMergeStatusPending {
						t.Fatalf("the changes are only in a workspace of a round with merge status %q", got.MergeStatus)
					}
				})
			}
		})
	}
}
