package workerruntime

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/tools"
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
	coord    workerrecords.Actor
	workerID string
}

func newLaneWorker(t *testing.T) *laneWorker {
	t.Helper()
	return newLaneWorkerIn(t, mountedSelector())
}

func newLaneWorkerIn(t *testing.T, workspaces *adapter.Selector) *laneWorker {
	t.Helper()
	f := newEngineFixture(t)
	f.selector = workspaces
	f.bindWorkspace(workspaces)
	return f.newLaneWorker()
}

func (f *engineFixture) newLaneWorker() *laneWorker {
	f.t.Helper()
	ctx := f.t.Context()
	testdbseed.InsertSession(f.t, f.database, "coord", testdbseed.DefaultProjectID)
	now := timelayout.Format(time.Now().UTC())
	_, err := f.database.ExecContext(ctx, `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('child', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'implementer', ?, ?, ?, 'coord', NULL)`, testdbseed.DefaultProjectID, now, now, now)
	testutil.FailErr(f.t, "insert child session", err)
	w := &laneWorker{
		engineFixture: f, records: workerrecords.New(f.database),
		coord: workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"},
	}
	w.bindRecords()
	created, err := w.records.CreateWorker(ctx, w.coord, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{
		Name: "fixer", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child",
	})
	testutil.FailErr(f.t, "create worker", err)
	w.workerID = created.WorkerID
	return w
}

// bindRecords gives the running engine the worker records, as its start does.
func (w *laneWorker) bindRecords() {
	w.engine.LaneRoots = w.records.OpenLaneRoots
	w.useRecords(w.records)
	session.SetRoundCheckpoints(func(jobID string) (string, bool, error) {
		round, ok, err := w.records.RoundByJob(w.t.Context(), jobID)
		return round.CheckpointID, ok, err
	})
	w.t.Cleanup(func() { session.SetRoundCheckpoints(nil) })
}

func (w *laneWorker) admitRound(jobID string) string {
	w.t.Helper()
	ctx := w.t.Context()
	_, err := w.engine.Queue.Enqueue(ctx, api.WorkerTask{
		ID: jobID, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
		WorkspacePath: w.project, WorkspaceRootID: fixtureRootID, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
		AgentType: "implementer", Prompt: jobID, Brief: jobID, ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(w.t, "enqueue "+jobID, err)
	_, err = w.records.AdmitRound(ctx, w.coord, workerrecords.Op{ID: "admit-" + jobID}, w.workerID, workerrecords.RoundSpec{
		JobID: jobID, ExecutionTarget: "local",
	})
	testutil.FailErr(w.t, "admit "+jobID, err)
	return jobID
}

func (w *laneWorker) startRound(jobID string) *api.WorkerTask {
	w.t.Helper()
	ctx := w.t.Context()
	w.admitRound(jobID)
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
	w.useRecords(workerrecords.New(closed))
	return w.bindRecords
}

// useRecords gives the running engine the lanes that records name.
func (w *laneWorker) useRecords(records *workerrecords.Store) {
	w.lanes = &worker.WorkerLanes{
		Lanes: workerlane.New(w.engine.Workspace, records), Records: records, State: workerlane.NewM14State(w.engine.Queue),
	}
	w.engine.Queue.Branches.SetWorkerLanes(w.lanes)
}

// A round that was stopped leaves its worker able to deliver from the workspace that it keeps.
func TestTheRoundAfterAStopDeliversFromTheKeptWorkspace(t *testing.T) {
	w := newLaneWorkerIn(t, materializedSelector())
	stopped := w.startRound("job-1")
	writeTreeFile(t, stopped.WorkspaceRoot, "app.txt", "first round\n")
	testutil.FailErr(t, "stop the round", w.engine.Queue.Cancel(t.Context(), stopped.ID, nil))

	next := w.startRound("job-2")
	if next.WorkspaceRoot != stopped.WorkspaceRoot {
		t.Fatalf("the next round runs in %s, want %s", next.WorkspaceRoot, stopped.WorkspaceRoot)
	}
	writeTreeFile(t, next.WorkspaceRoot, "keep.txt", "second round\n")
	_, err := w.engine.Queue.Complete(t.Context(), next, api.WorkerResult{Status: "complete", Summary: "done"})
	testutil.FailErr(t, "finish the next round", err)

	dir, id, ok := workspace.BranchCheckpoint(next.WorkspaceRoot)
	if !ok {
		t.Fatal("the next round delivered no checkpoint")
	}
	store, err := checkpoint.NewStore(dir)
	testutil.FailErr(t, "open the checkpoints", err)
	delivered, err := store.LoadManifest(id)
	testutil.FailErr(t, "read the delivery", err)
	for _, path := range []string{"app.txt", "keep.txt"} {
		if !slices.ContainsFunc(delivered.Entries, func(e checkpoint.ManifestEntry) bool { return e.Path.Rel == path }) {
			t.Errorf("the delivery lacks %s: %+v", path, delivered.Entries)
		}
	}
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

// deletedWorkspaces notes every workspace the engine deletes as a finished job's own.
type deletedWorkspaces struct {
	*workspace.Manager
	roots []string
}

func (d *deletedWorkspaces) DestroyWorkerWorkspace(ctx context.Context, binding *workspace.Binding) error {
	d.roots = append(d.roots, binding.Root)
	return d.Manager.DestroyWorkerWorkspace(ctx, binding)
}

// A worker's workspace outlives its rounds. However a round ends, and whatever becomes of its
// changes, no failed read of the job or of the worker's round makes that workspace look like one
// that belongs to the job alone and goes with it.
func TestAWorkersWorkspaceIsNeverDeletedOnAnUnansweredRead(t *testing.T) {
	const edit = "unpromoted edit\n"
	finish := func(w *laneWorker, round *api.WorkerTask) error {
		_, err := w.engine.Queue.Complete(t.Context(), round, api.WorkerResult{Status: "complete", Summary: "done"})
		return err
	}
	fail := func(w *laneWorker, round *api.WorkerTask) error {
		_, err := w.engine.Queue.Fail(t.Context(), round, errors.New("provider failed"))
		return err
	}
	stop := func(w *laneWorker, round *api.WorkerTask) error {
		return w.engine.Queue.Cancel(t.Context(), round.ID, nil)
	}
	for name, c := range map[string]struct {
		unchanged, noCheckpoint bool
		end                     func(*laneWorker, *api.WorkerTask) error
		decide                  func(*worker.MergeService, string) error
	}{
		"finished without changes":    {end: finish, unchanged: true},
		"failed without changes":      {end: fail, unchanged: true},
		"failed without a checkpoint": {end: fail, noCheckpoint: true},
		"stopped without changes":     {end: stop, unchanged: true},
		"stopped without checkpoint":  {end: stop, noCheckpoint: true},
		"landed": {decide: func(merge *worker.MergeService, job string) error {
			_, err := merge.PromoteOverlay(t.Context(), "coord", job, api.PromoteOverlayInput{})
			return err
		}},
		"rejected": {decide: func(merge *worker.MergeService, job string) error {
			_, err := merge.RejectOverlay(t.Context(), "coord", job, "wrong approach")
			return err
		}},
	} {
		for _, record := range []string{"worker_jobs", "worker_rounds"} {
			for nth, fired := 1, true; fired; nth++ {
				t.Run(fmt.Sprintf("%s/%s read %d", name, record, nth), func(t *testing.T) {
					f := newEngineFixture(t)
					if c.noCheckpoint {
						f.losePublications()
					}
					database := f.failableQueue()
					defer func() { fired = database.Fired() }()
					f.bindWorkspace(adapter.NewSelector("", nil, nil, adapter.NewEagerCopyAdapter()))
					deleted := &deletedWorkspaces{Manager: f.engine.Workspace}
					f.engine.Queue.Branches.SetWorkerWorkspaceManager(deleted)
					w := f.newLaneWorker()
					w.useRecords(workerrecords.New(database))
					round := w.startRound("job-1")
					if !c.unchanged {
						writeTreeFile(t, round.WorkspaceRoot, "app.txt", edit)
					}
					// The round was claimed before it had a workspace.
					claimed := *round
					claimed.WorkspaceRoot = ""
					end := func() error { return c.end(w, &claimed) }
					if c.decide != nil {
						testutil.FailErr(t, "finish the round", finish(w, round))
						merge := &worker.MergeService{
							Queue: f.engine.Queue, Branches: f.engine.Queue.Branches, Store: f.engine.Promotions,
							Workspace: deleted, Lanes: w.lanes, DataDir: f.dataRoot,
						}
						end = func() error { return c.decide(merge, round.ID) }
					}

					var err error
					database.During("FROM "+record, nth, func() { err = end() })
					if err != nil && !database.Fired() {
						testutil.FailErr(t, "end the round", err)
					}
					if len(deleted.roots) != 0 {
						t.Fatalf("deleted %v", deleted.roots)
					}
					lane, ok, err := w.records.LatestPreparation(t.Context(), w.coord, w.workerID)
					if err != nil || !ok {
						t.Fatalf("the worker's workspace: %v, %v", ok, err)
					}
					_, err = os.Lstat(lane.PreparationRef)
					testutil.FailErr(t, "find the worker's workspace", err)
				})
			}
		}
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

// contextExecutor prepares a worker's tool context, as each turn of a real round does.
type contextExecutor struct {
	service *workerworkspace.Service
	prepare func(enrich func())
	failed  error
	attempt int
	// shown is what the last prepared workspace shows of app.txt.
	shown string
}

func (e *contextExecutor) Execute(ctx context.Context, task api.WorkerTask, _ worker.WorkerRunContext) (api.WorkerResult, error) {
	e.attempt++
	var err error
	enrich := func() {
		var out tools.ToolContext
		out, err = e.service.Enrich(workercontext.WithJob(ctx, task.ID), &api.Session{ID: "child", ParentSessionID: "coord"}, tools.ToolContext{})
		if err == nil && out.Source.WorkerBranchRoot != "" {
			raw, _ := os.ReadFile(filepath.Join(out.Source.WorkerBranchRoot, "app.txt"))
			e.shown = string(raw)
		}
	}
	if e.attempt == 1 {
		e.prepare(enrich)
		e.failed = err
	} else {
		enrich()
	}
	return api.WorkerResult{Status: "complete", Summary: "done"}, err
}

func (*contextExecutor) AbortWorkerRuntime(context.Context, api.WorkerTask) error { return nil }

// settledRound reports the end of one job; the store may hold other ended ones.
type settledRound struct {
	jobID string
	done  chan struct{}
}

func (settledRound) OnWorkerComplete(context.Context, string, api.WorkerResult) error { return nil }
func (settledRound) OnWorkerFailed(context.Context, string, error) error              { return nil }
func (s settledRound) OnOutcomeDelivered(_ context.Context, task api.WorkerTask) {
	if task.ID == s.jobID {
		close(s.done)
	}
}

// A worker without write access whose job or record could not be read once is
// not run on a guess, and its round finishes in a further attempt.
func TestAFailedReadDoesNotEndAReadingWorkersRound(t *testing.T) {
	for _, agent := range []string{"reviewer", "path-explorer"} {
		for _, read := range []string{"FROM worker_jobs", "FROM worker_rounds WHERE job_id"} {
			t.Run(agent+"/"+read, func(t *testing.T) {
				w := newLaneWorker(t)
				database := w.failableQueue()
				records := workerrecords.New(database)
				queue := w.engine.Queue
				queue.Branches.SetWorkerLanes(&worker.WorkerLanes{
					Lanes: workerlane.New(w.engine.Workspace, records), Records: records, State: workerlane.NewM14State(queue),
				})
				id, err := queue.Enqueue(t.Context(), api.WorkerTask{
					ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", WorkspacePath: w.project, WorkspaceRootID: fixtureRootID,
					Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, AgentType: agent, Prompt: "Read", Brief: "Read", ExecutionTarget: api.ExecutionTargetLocal,
				})
				testutil.FailErr(t, "enqueue", err)
				service := workerworkspace.New(nil, nil, nil)
				t.Cleanup(service.Close)
				service.SetTasks(queue)
				service.SetBranches(queue.Branches)
				executor := &contextExecutor{service: service, prepare: func(enrich func()) { database.During(read, 1, enrich) }}
				runUntilSettled(t, queue, id, executor)
				task, _ := queue.Get(id)
				if !testdbfixture.IsArmedFailure(executor.failed) || task.Status != api.WorkerStatusComplete || executor.attempt != 2 {
					t.Fatalf("round is %s after %d attempts, the first answered %v", task.Status, executor.attempt, executor.failed)
				}
			})
		}
	}
}

// Whatever read fails while a round is given its lane, the next attempt gets the lane.
func TestAFailedReadDoesNotRefuseARoundItsLane(t *testing.T) {
	for nth, fired := 1, true; fired; nth++ {
		t.Run(fmt.Sprintf("read %d", nth), func(t *testing.T) {
			w := newLaneWorker(t)
			database := w.failableQueue()
			w.records = workerrecords.New(database)
			w.bindRecords()
			queue := w.engine.Queue
			id := w.admitRound("job-1")
			service := workerworkspace.New(nil, nil, func(string) (tools.BranchWorkspace, error) { return nil, nil })
			t.Cleanup(service.Close)
			service.SetTasks(queue)
			service.SetBranches(queue.Branches)
			executor := &contextExecutor{service: service, prepare: func(enrich func()) { database.During("SELECT", nth, enrich) }}
			runUntilSettled(t, queue, id, executor)
			fired = database.Fired()
			attempts := 1
			if executor.failed != nil {
				attempts = 2
			}
			task, _ := queue.Get(id)
			if task.Status != api.WorkerStatusComplete || executor.attempt != attempts {
				t.Fatalf("round is %s after %d attempts, the first answered %v", task.Status, executor.attempt, executor.failed)
			}
		})
	}
}

// usableCheckpoints leaves reading a checkpoint to the preparation of the workspace.
type usableCheckpoints struct{}

func (usableCheckpoints) VerifyCheckpointReconstructible(context.Context, string) (checkpoint.Manifest, error) {
	return checkpoint.Manifest{}, nil
}

// A checkpoint that cannot be read once costs a round one attempt; one that is gone ends it.
func TestAnUnreadCheckpointDoesNotEndTheRoundThatStartsFromIt(t *testing.T) {
	for _, part := range []string{"manifest", "content"} {
		for _, reader := range []string{"admission", "preparation"} {
			for _, gone := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/gone=%v", part, reader, gone), func(t *testing.T) {
					w := newLaneWorker(t)
					path := w.sealedResult("job-1", "cp-A", part)
					lanes := &worker.WorkerLanes{
						Lanes: workerlane.New(w.engine.Workspace, w.records), Records: w.records,
						State: workerlane.NewM14State(w.engine.Queue), Checkpoints: w.engine.Recovery,
					}
					if reader == "preparation" {
						lanes.Checkpoints = usableCheckpoints{}
					}
					queue := w.engine.Queue
					queue.Branches.SetWorkerLanes(lanes)
					id := w.admitStackedRound("job-2", "job-1")

					service := workerworkspace.New(nil, nil, func(string) (tools.BranchWorkspace, error) { return nil, nil })
					t.Cleanup(service.Close)
					service.SetTasks(queue)
					service.SetBranches(queue.Branches)
					executor := &contextExecutor{service: service, prepare: func(enrich func()) {
						if gone {
							testutil.FailErr(t, "remove the file", os.Remove(path))
							enrich()
							return
						}
						restore := makeUnreadable(t, path)
						enrich()
						restore()
					}}
					runUntilSettled(t, queue, id, executor)
					task, _ := queue.Get(id)
					want, attempts := api.WorkerStatusComplete, 2
					if gone {
						want, attempts = api.WorkerStatusFailed, 1
					}
					if executor.failed == nil || task.Status != want || executor.attempt != attempts {
						t.Fatalf("round is %s after %d attempts, the first answered %v", task.Status, executor.attempt, executor.failed)
					}
				})
			}
		}
	}
}

// makeUnreadable fails every read of a file, for every user, while the file is not absent.
func makeUnreadable(t *testing.T, path string) (restore func()) {
	t.Helper()
	kept := filepath.Join(t.TempDir(), "kept")
	testutil.FailErr(t, "move the file away", os.Rename(path, kept))
	testutil.FailErr(t, "link the file to itself", os.Symlink(path, path))
	return func() {
		testutil.FailErr(t, "put the file back", os.Rename(kept, path))
	}
}

// sealedResult finishes a round whose changes are a checkpoint, and names one file of it.
func (w *laneWorker) sealedResult(jobID, checkpointID, part string) string {
	w.t.Helper()
	round := w.startRound(jobID)
	lane := *round
	lane.ID = filepath.Base(round.WorkspaceRoot)
	view := w.liveView(round.WorkspaceRoot)
	mutate(w.t, view, checkpointID+"\n")
	w.publish(&lane, view, checkpointID)
	now := timelayout.Format(time.Now().UTC())
	ctx := w.t.Context()
	_, err := w.database.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete', merge_status = 'pending', completed_at = ? WHERE id = ?`, now, jobID)
	testutil.FailErr(w.t, "complete the round", err)
	_, err = w.database.ExecContext(ctx, `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', ?)`, "result-"+jobID, jobID, now)
	testutil.FailErr(w.t, "insert result", err)
	_, err = w.database.ExecContext(ctx, `UPDATE worker_rounds SET settled_at = ?, checkpoint_id = ? WHERE job_id = ?`, now, checkpointID, jobID)
	testutil.FailErr(w.t, "settle the round", err)
	return w.checkpointFile(checkpointID, part)
}

// checkpointFile names the manifest of a checkpoint, or its stored content of app.txt.
func (f *engineFixture) checkpointFile(checkpointID, part string) string {
	f.t.Helper()
	store := checkpointStore(f)
	if part == "manifest" {
		return filepath.Join(store.RootDir(), "checkpoints", checkpointID, "manifest.json")
	}
	manifest, err := store.LoadManifest(checkpointID)
	testutil.FailErr(f.t, "read the checkpoint", err)
	for _, entry := range manifest.Entries {
		if entry.Path == primaryPath {
			return store.BlobPath(entry.Final.SHA256)
		}
	}
	f.t.Fatalf("the checkpoint has no %v", primaryPath)
	return ""
}

// admitStackedRound queues the first round of another worker, which starts from baseJob's result.
func (w *laneWorker) admitStackedRound(jobID, baseJob string) string {
	w.t.Helper()
	ctx := w.t.Context()
	created, err := w.records.CreateWorker(ctx, w.coord, workerrecords.Op{ID: "create-" + jobID}, workerrecords.WorkerSpec{
		Name: "stacker", AgentType: "implementer", ScopeMode: "write",
	})
	testutil.FailErr(w.t, "create the stacked worker", err)
	id, err := w.engine.Queue.Enqueue(ctx, api.WorkerTask{
		ID: jobID, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", WorkspacePath: w.project, WorkspaceRootID: fixtureRootID,
		Scope:     &api.TaskScope{Mode: api.TaskScopeModeWrite, BaseOverlayID: baseJob},
		AgentType: "implementer", Prompt: jobID, Brief: jobID, ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(w.t, "enqueue "+jobID, err)
	_, err = w.records.AdmitRound(ctx, w.coord, workerrecords.Op{ID: "admit-" + jobID}, created.WorkerID, workerrecords.RoundSpec{JobID: id, ExecutionTarget: "local"})
	testutil.FailErr(w.t, "admit "+jobID, err)
	return id
}

// runUntilSettled lets a poller run a queued job to its end.
func runUntilSettled(t *testing.T, queue *worker.SQLQueue, jobID string, executor worker.WorkerExecutor) {
	t.Helper()
	settled := settledRound{jobID: jobID, done: make(chan struct{})}
	poller := worker.NewLocalWorkerPoller(queue, executor, worker.DefaultWorkersConfig(), settled)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- poller.Run(ctx) }()
	<-settled.done
	cancel()
	<-done
}

// Whose workspace a round runs in is asked once, when it gets it.
func TestAReviewerInItsViewNeedsNoRecord(t *testing.T) {
	w := newLaneWorker(t)
	view := w.startRound("job-1").WorkspaceRoot
	_, err := w.database.ExecContext(t.Context(), `UPDATE worker_jobs SET scope_json = '{"mode":"read"}' WHERE id = 'job-1'`)
	testutil.FailErr(t, "make the round a reading one", err)
	service := workerworkspace.New(nil, nil, func(string) (tools.BranchWorkspace, error) { return nil, nil })
	t.Cleanup(service.Close)
	service.SetTasks(w.engine.Queue)
	service.SetBranches(w.engine.Queue.Branches)
	restore := w.loseRecords()
	defer restore()
	out, err := service.Enrich(workercontext.WithJob(t.Context(), "job-1"), &api.Session{ID: "child", ParentSessionID: "coord"}, tools.ToolContext{})
	testutil.FailErr(t, "prepare a turn", err)
	if out.Source.WorkerBranchRoot != view || !out.Source.ReadOnly {
		t.Fatalf("the turn runs in %q, read-only=%v", out.Source.WorkerBranchRoot, out.Source.ReadOnly)
	}
	claimed, err := w.engine.Queue.Branches.ClaimWorkerBranch(t.Context(), "job-1")
	testutil.FailErr(t, "claim again", err)
	if claimed.WorkspaceRoot != view {
		t.Fatalf("claimed %q", claimed.WorkspaceRoot)
	}
}

// losePublications starts an engine that cannot publish a checkpoint.
func (f *engineFixture) losePublications() {
	f.t.Helper()
	f.faults = func(phase recovery.TransitionPhase, _ string) error {
		if phase == recovery.PhasePublication {
			return errors.New("the checkpoint cannot be published")
		}
		return nil
	}
	f.boot()
}

// failableQueue gives the engine a queue whose job reads can be made to fail once.
func (f *engineFixture) failableQueue() *testdbfixture.FailOnce {
	database := &testdbfixture.FailOnce{Handle: f.database}
	services := worker.NewSQLServices(database, 0)
	f.engine.Queue, f.engine.Promotions = services.Queue, services.Promotions
	f.engine.Queue.Branches.SetWorkerWorkspaceManager(f.engine.Workspace)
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

// A job that no read can make whole again is still shown, can be stopped, and keeps its changes.
func TestAWorkerWithADamagedJobCanBeStopped(t *testing.T) {
	const edit = "unpromoted edit\n"
	for column, value := range map[string]string{
		"merge_status": "unheard-of", "created_at": "yesterday", "started_at": "yesterday", "workspace_relpath": "/elsewhere", "scope_json": `{"mode":7}`,
	} {
		t.Run(column, func(t *testing.T) {
			f := newEngineFixture(t)
			task := f.claimMaterializedWorker()
			writeTreeFile(t, task.WorkspaceRoot, "app.txt", edit)
			testdbseed.InsertSession(t, f.database, "coord", testdbseed.DefaultProjectID)
			_, err := f.database.ExecContext(t.Context(), `UPDATE worker_jobs SET parent_session_id = 'coord', `+column+` = ? WHERE id = ?`, value, task.ID)
			testutil.FailErr(t, "damage the job", err)
			queue := f.engine.Queue
			if _, _, err := queue.ReadTask(t.Context(), task.ID); err == nil {
				t.Fatal("a damaged job was read as a whole one")
			}

			shown, err := queue.ListReadable(t.Context(), worker.JobScope{ProjectID: testdbseed.DefaultProjectID, SessionID: "coord"})
			testutil.FailErr(t, "show the session's workers", err)
			if len(shown) != 1 || shown[0].ID != task.ID || shown[0].Status != api.WorkerStatusRunning {
				t.Fatalf("shown = %+v", shown)
			}
			stopped, err := (&worker.CancelService{Queue: queue}).CancelJob(t.Context(), task.ID, "")
			testutil.FailErr(t, "stop", err)
			var status string
			testutil.FailErr(t, "read status", f.database.QueryRowContext(t.Context(), `SELECT status FROM worker_jobs WHERE id = ?`, task.ID).Scan(&status))
			if stopped.Status != api.WorkerStatusCanceled || status != string(api.WorkerStatusCanceled) {
				t.Fatalf("stop answered %s, the job is %s", stopped.Status, status)
			}
			_, err = queue.ListPendingOutcomes(t.Context())
			testutil.FailErr(t, "list outcomes for every worker", err)

			// A sweep that cannot read the job removes nothing, whether or not it reports that.
			_, _ = f.engine.ReconcileWorkerSandboxes(t.Context(), []string{f.project})
			if got := f.keptChange(task, "app.txt"); got != edit {
				t.Fatalf("kept %q", got)
			}
		})
	}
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
						f.losePublications()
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
					// An ended round names its workspace while a decision or a checkpoint is still owed.
					if _, err := os.Lstat(task.WorkspaceRoot); err == nil && got.MergeStatus != api.WorkerMergeStatusPending && got.KeptWorkspace != task.WorkspaceRoot {
						t.Fatalf("the changes are only in a workspace of a round with merge status %q", got.MergeStatus)
					}
					_, err = f.engine.ReconcileWorkerSandboxes(t.Context(), []string{f.project})
					testutil.FailErr(t, "clean up when the project opens", err)
					if kept := f.keptChange(task, "app.txt"); kept != edit {
						t.Fatalf("kept %q after the clean-up", kept)
					}
				})
			}
		})
	}
}

// A finished round whose changes nothing captured is not recorded as one that has none.
func TestARoundDoesNotFinishWithoutTheChangesItCouldNotCapture(t *testing.T) {
	for name, closed := range map[string]bool{"its view is gone": false, "its record cannot be read": true} {
		t.Run(name, func(t *testing.T) {
			if closed && os.Geteuid() == 0 {
				t.Skip("root reads a closed file")
			}
			f := newEngineFixture(t)
			_, err := f.engine.Queue.Enqueue(t.Context(), api.WorkerTask{
				ProjectID: testdbseed.DefaultProjectID, WorkspacePath: f.project, WorkspaceRootID: fixtureRootID,
				Scope:     &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}},
				AgentType: "implementer", Prompt: "Change app.txt", Brief: "Change app.txt",
			})
			testutil.FailErr(t, "enqueue", err)
			task, err := f.engine.Queue.ClaimNext(t.Context(), worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
			testutil.FailErr(t, "claim", err)

			// The workspace an engine finds when it has no view of it.
			task.WorkspaceRoot = filepath.Join(f.engine.BranchRoot, "project", task.ID)
			writeTreeFile(t, task.WorkspaceRoot, "app.txt", "unpromoted edit\n")
			metaDir := enginepaths.MetaDirForBranchRoot(task.WorkspaceRoot)
			testutil.FailErr(t, "write the record", workspace.WriteJobMeta(metaDir, workspace.JobMeta{
				FormatVersion: workspace.JobMetaFormatV2, SnapshotComplete: true,
				Roots:              []workspace.JobMetaRoot{{ID: fixtureRootID, Label: fixtureRootID, Path: f.project, IsPrimary: true}},
				JobMetaPreparation: workspace.JobMetaPreparation{PreparationKind: adapter.PreparationMounted, VisibilityMode: adapter.VisibilityLive},
			}))
			record := filepath.Join(metaDir, "state.json")
			if closed {
				testutil.FailErr(t, "close the record", os.Chmod(record, 0))
				if _, err := os.ReadFile(record); !errors.Is(err, os.ErrPermission) {
					t.Fatalf("the closed record can be read: %v", err)
				}
			}

			won, err := f.engine.Queue.Complete(t.Context(), task, api.WorkerResult{Status: "complete", Summary: "done"})
			testutil.FailErr(t, "open the record", os.Chmod(record, 0o600))
			if err == nil {
				got, _ := f.engine.Queue.Get(task.ID)
				t.Fatalf("the round finished: won=%v status=%s merge=%q", won, got.Status, got.MergeStatus)
			}
			if edit := f.keptChange(task, "app.txt"); edit != "unpromoted edit\n" {
				t.Fatalf("the workspace has %q", edit)
			}
		})
	}
}

// A workspace that cannot be made because a file was not readable costs a round one attempt.
func TestAnUnreadFileDoesNotEndTheRoundThatNeedsAWorkspace(t *testing.T) {
	for _, lane := range []bool{false, true} {
		t.Run(fmt.Sprintf("lane=%v", lane), func(t *testing.T) {
			w := newLaneWorkerIn(t, materializedSelector())
			queue := w.engine.Queue
			var id string
			if lane {
				id = w.admitRound("job-1")
			} else {
				var err error
				id, err = queue.Enqueue(t.Context(), api.WorkerTask{
					ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", WorkspacePath: w.project, WorkspaceRootID: fixtureRootID,
					Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}, AgentType: "implementer", Prompt: "Write", Brief: "Write", ExecutionTarget: api.ExecutionTargetLocal,
				})
				testutil.FailErr(t, "enqueue", err)
			}
			service := workerworkspace.New(nil, nil, func(string) (tools.BranchWorkspace, error) { return nil, nil })
			t.Cleanup(service.Close)
			service.SetTasks(queue)
			service.SetBranches(queue.Branches)
			before := treeFiles(t, w.project)
			placements := filepath.Join(w.stateRoot, enginepaths.WorkerPlacementsFileName)
			executor := &contextExecutor{service: service, prepare: func(enrich func()) {
				testutil.FailErr(t, "link the placements to themselves", os.Symlink(placements, placements))
				enrich()
				testutil.FailErr(t, "remove the link", os.Remove(placements))
			}}
			runUntilSettled(t, queue, id, executor)
			task, _ := queue.Get(id)
			if executor.failed == nil || task.Status != api.WorkerStatusComplete || executor.attempt != 2 {
				t.Fatalf("round is %s after %d attempts, the first answered %v", task.Status, executor.attempt, executor.failed)
			}
			if after := treeFiles(t, w.project); !maps.Equal(before, after) || executor.shown != "trunk\n" {
				t.Fatalf("the project holds %v, want %v; the workspace showed %q", after, before, executor.shown)
			}
		})
	}
}

// A stop that cannot tell whether its worker may write leaves the worker's lane to a person.
func TestStoppingAWorkerWithAnUnknownScopeKeepsItsLane(t *testing.T) {
	w := newLaneWorkerIn(t, materializedSelector())
	round := w.startRound("job-1")
	writeTreeFile(t, round.WorkspaceRoot, "app.txt", "unpromoted edit\n")
	before := treeFiles(t, round.WorkspaceRoot)
	_, err := w.database.ExecContext(t.Context(), `UPDATE worker_jobs SET scope_json = '{"mode":7}' WHERE id = 'job-1'`)
	testutil.FailErr(t, "damage the scope", err)

	stopped, err := (&worker.CancelService{Queue: w.engine.Queue}).CancelJob(t.Context(), "job-1", "")
	testutil.FailErr(t, "stop", err)
	if stopped.Status != api.WorkerStatusCanceled {
		t.Fatalf("stop answered %s", stopped.Status)
	}
	if after := treeFiles(t, round.WorkspaceRoot); !maps.Equal(before, after) {
		t.Fatalf("the lane holds %v, want %v", after, before)
	}
	if next := w.startRound("job-2"); next.WorkspaceRoot != round.WorkspaceRoot {
		t.Fatalf("the next round runs in %s, want %s", next.WorkspaceRoot, round.WorkspaceRoot)
	}
}

// A stop touches only the folder that is its worker's own.
func TestStoppingAWorkerThatNamesAnotherFolderTouchesNone(t *testing.T) {
	for name, address := range map[string]func(own, other string) string{
		"every worker of the project": func(own, _ string) string { return filepath.Dir(own) },
		"another worker":              func(_, other string) string { return other },
		"a folder in its own":         func(own, _ string) string { return own + "/dir" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newEngineFixture(t)
			other, task := f.claimMaterializedWorker(), f.claimMaterializedWorker()
			writeTreeFile(t, other.WorkspaceRoot, "app.txt", "of the other\n")
			writeTreeFile(t, task.WorkspaceRoot, "dir/app.txt", "its own\n")
			relative := func(root string) string {
				rel, err := filepath.Rel(f.dataRoot, root)
				testutil.FailErr(t, "address of "+root, err)
				return rel
			}
			_, err := f.database.ExecContext(t.Context(), `UPDATE worker_jobs SET workspace_relpath = ? WHERE id = ?`,
				address(relative(task.WorkspaceRoot), relative(other.WorkspaceRoot)), task.ID)
			testutil.FailErr(t, "damage the address", err)
			before := [2]map[string]string{treeFiles(t, other.WorkspaceRoot), treeFiles(t, task.WorkspaceRoot)}

			_, err = (&worker.CancelService{Queue: f.engine.Queue}).CancelJob(t.Context(), task.ID, "")
			testutil.FailErr(t, "stop", err)
			after := [2]map[string]string{treeFiles(t, other.WorkspaceRoot), treeFiles(t, task.WorkspaceRoot)}
			if !maps.Equal(before[0], after[0]) || !maps.Equal(before[1], after[1]) {
				t.Fatalf("the folders hold %v, want %v", after, before)
			}
		})
	}
}

// One damaged worker does not keep the others of its session, project root or run from stopping.
func TestADamagedWorkerDoesNotBlockAStopOfSeveral(t *testing.T) {
	for name, stop := range map[string]func(*engineFixture) error{
		"session": func(f *engineFixture) error {
			return (&worker.CancelService{Queue: f.engine.Queue}).AbortAllWorkers(f.t.Context(), "coord", testdbseed.DefaultProjectID, "")
		},
		"project root": func(f *engineFixture) error {
			roots := []projectroot.RootRef{{ID: fixtureRootID, Label: fixtureRootID, Path: f.project, IsPrimary: true}}
			return (&worker.CancelService{Queue: f.engine.Queue}).AbortWorkersForRoot(f.t.Context(), testdbseed.DefaultProjectID, fixtureRootID, roots, "")
		},
		"run": func(f *engineFixture) error {
			return (&worker.RunStopService{Queue: f.engine.Queue}).CancelWorkersByRunID(f.t.Context(), "run-1", "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newEngineFixture(t)
			testdbseed.InsertSession(t, f.database, "coord", testdbseed.DefaultProjectID)
			ids := []string{f.claimMaterializedWorker().ID, f.claimMaterializedWorker().ID}
			_, err := f.database.ExecContext(t.Context(), `UPDATE worker_jobs SET parent_session_id = 'coord', workflow_run_id = 'run-1'`)
			testutil.FailErr(t, "give the workers a session and a run", err)
			_, err = f.database.ExecContext(t.Context(), `UPDATE worker_jobs SET created_at = 'yesterday' WHERE id = ?`, ids[0])
			testutil.FailErr(t, "damage a job", err)
			testutil.FailErr(t, "stop", stop(f))
			for _, id := range ids {
				var status string
				testutil.FailErr(t, "read status", f.database.QueryRowContext(t.Context(), `SELECT status FROM worker_jobs WHERE id = ?`, id).Scan(&status))
				if status != string(api.WorkerStatusCanceled) {
					t.Fatalf("worker %s is %s", id, status)
				}
			}
		})
	}
}

// Maintenance finishes a recorded stop when the job's lease does not say when it ends.
func TestARecordedStopFinishesWithADamagedLease(t *testing.T) {
	f := newEngineFixture(t)
	task := f.claimMaterializedWorker()
	_, err := f.engine.Queue.RequestCancellation(t.Context(), task.ID)
	testutil.FailErr(t, "record the stop", err)
	_, err = f.database.ExecContext(t.Context(), `UPDATE worker_jobs SET lease_expires_at = 'soon' WHERE id = ?`, task.ID)
	testutil.FailErr(t, "damage the lease", err)
	_, err = f.engine.Queue.RecoverExpiredClaims(t.Context())
	testutil.FailErr(t, "recover", err)
	if got, _ := f.engine.Queue.Get(task.ID); got == nil || got.Status != api.WorkerStatusCanceled {
		t.Fatalf("the worker is %+v", got)
	}
}

// TestStoppedRoundAfterRepublishedCheckpointCapturesNewEdit verifies that a
// checkpoint republished at startup (with an empty or prior round owner) is not
// reused as the result of a running round that edits the folder and is stopped.
func TestStoppedRoundAfterRepublishedCheckpointCapturesNewEdit(t *testing.T) {
	f := newEngineFixture(t)
	f.boot()
	task := f.claimMaterializedWorker()
	writeTreeFile(t, task.WorkspaceRoot, "app.txt", "before restart\n")

	// Publish a checkpoint whose metadata names no round owner (as a lost
	// checkpoint republished without an owner would leave behind).
	oldCP, err := workspace.PublishRoundCheckpoint(t.Context(), task.WorkspaceRoot, "")
	testutil.FailErr(t, "publish unowned checkpoint", err)
	if oldCP == "" {
		t.Fatal("expected non-empty checkpoint")
	}

	// Simulate restart: boot a fresh engine so the materialized branch is
	// reopened, make another edit, and stop the round.
	f.boot()
	testutil.FailErr(t, "recover views after restart", f.engine.RecoverWorkerViews(t.Context()))
	const afterEdit = "edited after restart\n"
	writeTreeFile(t, task.WorkspaceRoot, "app.txt", afterEdit)

	testutil.FailErr(t, "stop round after edit", f.engine.Queue.Cancel(t.Context(), task.ID, nil))
	got, ok := f.engine.Queue.Get(task.ID)
	if !ok || got.Status != api.WorkerStatusCanceled || got.MergeStatus != api.WorkerMergeStatusPending {
		t.Fatalf("stopped round = %+v, want canceled with pending merge", got)
	}
	if got.WorkspaceOverlayPath == oldCP {
		t.Fatalf("stopped round reused unowned checkpoint %q instead of publishing the new edit", oldCP)
	}
	if content := f.keptChange(task, "app.txt"); content != afterEdit {
		t.Fatalf("stopped result content = %q, want %q", content, afterEdit)
	}
}

// TestEndedRoundKeepsWorkspaceWhenRecordMissingOrUnreadable verifies that a
// stopped round whose job metadata is missing or unreadable on restart keeps
// its workspace, notice, and unsaved reason instead of settling as "nothing to
// keep", and publishes once the record is restored.
func TestEndedRoundKeepsWorkspaceWhenRecordMissingOrUnreadable(t *testing.T) {
	for _, mode := range []string{"missing", "unreadable"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "unreadable" && os.Geteuid() == 0 {
				t.Skip("root reads a closed file")
			}
			f := newEngineFixture(t)
			f.losePublications()
			task := f.claimMaterializedWorker()
			const edit = "unsaved edit across missing record\n"
			writeTreeFile(t, task.WorkspaceRoot, "app.txt", edit)

			// Stop the round while publications fail so its changes stay unsaved
			// in its workspace across restarts.
			testutil.FailErr(t, "stop round with unsaved changes", f.engine.Queue.Cancel(t.Context(), task.ID, nil))
			got, ok := f.engine.Queue.Get(task.ID)
			if !ok || got.Status != api.WorkerStatusCanceled || got.KeptWorkspace == "" || got.Result == nil || got.Result.UnsavedChanges == "" {
				t.Fatalf("stopped with publication failure = %+v, want kept workspace and unsaved reason", got)
			}

			// Make the job metadata unavailable before restarting: KeepAllEndedChanges
			// must NOT treat it as "nothing to keep" or drop KeptWorkspace.
			record := filepath.Join(enginepaths.MetaDirForBranchRoot(task.WorkspaceRoot), "state.json")
			savedRecord, err := os.ReadFile(record)
			testutil.FailErr(t, "read job meta", err)
			if mode == "missing" {
				testutil.FailErr(t, "remove job meta", os.Remove(record))
			} else {
				testutil.FailErr(t, "close job meta", os.Chmod(record, 0))
				t.Cleanup(func() { _ = os.Chmod(record, 0o600) })
			}

			f.faults = nil
			f.boot()
			_ = f.engine.RecoverWorkerViews(t.Context())
			afterRestart, ok := f.engine.Queue.Get(task.ID)
			if !ok || afterRestart.KeptWorkspace == "" || afterRestart.MergeStatus != api.WorkerMergeStatusAborted || afterRestart.Result == nil || afterRestart.Result.UnsavedChanges == "" {
				t.Fatalf("after restart without record = %+v, want kept workspace and unsaved reason preserved", afterRestart)
			}
			if _, err := os.Lstat(task.WorkspaceRoot); err != nil {
				t.Fatalf("workspace folder disappeared without record: %v", err)
			}

			// Restore the record and restart again: now the changes publish.
			if mode == "missing" {
				testutil.FailErr(t, "restore job meta", os.WriteFile(record, savedRecord, 0o600))
			} else {
				testutil.FailErr(t, "reopen job meta", os.Chmod(record, 0o600))
			}
			f.boot()
			testutil.FailErr(t, "recover views with restored record", f.engine.RecoverWorkerViews(t.Context()))
			settled, ok := f.engine.Queue.Get(task.ID)
			if !ok || settled.MergeStatus != api.WorkerMergeStatusPending || settled.KeptWorkspace != "" {
				t.Fatalf("after record restored = %+v, want pending merge with cleared kept workspace", settled)
			}
			if _, cpID, hasCP := workspace.BranchCheckpoint(task.WorkspaceRoot); !hasCP || cpID == "" {
				t.Fatalf("after record restored: expected published branch checkpoint, got has=%v id=%q", hasCP, cpID)
			}
			if content := f.keptChange(task, "app.txt"); content != edit {
				t.Fatalf("published content = %q, want %q", content, edit)
			}
		})
	}
}

// TestEndedRoundSettlesOnlyWhenMountedViewRecordedReleased verifies that a
// mounted branch with no live view stays unsaved until the recovery journal
// records that its view was released, and settles cleanly once released.
func TestEndedRoundSettlesOnlyWhenMountedViewRecordedReleased(t *testing.T) {
	f := newEngineFixture(t)
	f.boot()
	_, err := f.engine.Queue.Enqueue(t.Context(), api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, WorkspacePath: f.project, WorkspaceRootID: fixtureRootID,
		Scope:     &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}},
		AgentType: "implementer", Prompt: "Change app.txt", Brief: "Change app.txt",
	})
	testutil.FailErr(t, "enqueue", err)
	task, err := f.engine.Queue.ClaimNext(t.Context(), worker.ClaimRequest{
		ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "claim", err)

	task.WorkspaceRoot = filepath.Join(f.engine.BranchRoot, "project", task.ID)
	writeTreeFile(t, task.WorkspaceRoot, "app.txt", "mounted edit\n")
	metaDir := enginepaths.MetaDirForBranchRoot(task.WorkspaceRoot)
	testutil.FailErr(t, "write mounted meta", workspace.WriteJobMeta(metaDir, workspace.JobMeta{
		FormatVersion: workspace.JobMetaFormatV2, SnapshotComplete: true,
		ViewID: "view-1",
		Roots:  []workspace.JobMetaRoot{{ID: fixtureRootID, Label: fixtureRootID, Path: f.project, IsPrimary: true}},
		JobMetaPreparation: workspace.JobMetaPreparation{
			PreparationKind: adapter.PreparationMounted,
			VisibilityMode:  adapter.VisibilityLive,
		},
	}))
	bound, err := worker.NewSQLStore(f.database).SetWorkerWorkspace(t.Context(), task.ID, task.WorkspaceRoot, "")
	testutil.FailErr(t, "bind mounted workspace", err)
	if !bound {
		t.Fatal("failed to bind mounted workspace")
	}

	// Mark the job as a stopped round with unsaved changes still pointing at the
	// mounted workspace, with no live view and no release record yet.
	now := timelayout.Format(time.Now().UTC())
	_, err = f.database.ExecContext(t.Context(),
		`UPDATE worker_jobs SET status = 'canceled', merge_status = 'aborted', completed_at = ?, result_json = '{"status":"canceled","unsaved_changes":"view missing"}' WHERE id = ?`,
		now, task.ID)
	testutil.FailErr(t, "mark stopped unsaved mounted round", err)

	// Without a release record in the recovery journal, KeepEndedChanges keeps the folder unsaved.
	testutil.FailErr(t, "keep ended changes before release", f.engine.Queue.Branches.KeepEndedChanges(t.Context(), task.WorkspaceRoot))
	got, ok := f.engine.Queue.Get(task.ID)
	if !ok || got.Status != api.WorkerStatusCanceled || got.KeptWorkspace == "" || got.MergeStatus != api.WorkerMergeStatusAborted {
		t.Fatalf("unreleased mount after KeepEndedChanges = %+v, want kept workspace preserved", got)
	}

	// Once the recovery journal records that the mounted view was released,
	// KeepEndedChanges has positive proof and settles the round cleanly.
	testutil.FailErr(t, "save journal", f.engine.Recovery.SaveWorkerJournal(recovery.WorkerLifecycleJournal{
		FormatVersion: 1,
		WorkerID:      task.ID,
		TaskID:        task.ID,
		ProjectID:     testdbseed.DefaultProjectID,
		ViewID:        "view-1",
		AdapterID:     adapter.AdapterFUSELinux,
	}))
	testutil.FailErr(t, "record release", f.engine.Recovery.RecordTransition(
		task.ID, "view-1", recovery.PhaseRelease, recovery.StateCommitted, "", "release", nil, false,
	))
	testutil.FailErr(t, "settle released mount", f.engine.Queue.Branches.KeepEndedChanges(t.Context(), task.WorkspaceRoot))
	settled, ok := f.engine.Queue.Get(task.ID)
	if !ok || settled.KeptWorkspace != "" {
		t.Fatalf("released mount after KeepEndedChanges = %+v, want cleared kept workspace", settled)
	}
}
