package workerruntime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/branchretention"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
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
		Lanes: workerlane.New(w.engine.Workspace, records), Records: records, State: workerlane.NewM14State(w.engine.Queue),
	}
	w.engine.Queue.Branches.SetWorkerLanes(lanes)
	return lanes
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
	w.useRecords(workerrecords.New(closed))
	return func() { w.useRecords(w.records) }
}

// A round that was stopped leaves its worker able to deliver from the workspace that it keeps.
func TestTheRoundAfterAStopDeliversFromTheKeptWorkspace(t *testing.T) {
	f := newEngineFixture(t)
	f.bindWorkspace(materializedSelector())
	w := f.newLaneWorker()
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
					f.bindWorkspace(materializedSelector())
					deleted := &deletedWorkspaces{Manager: f.engine.Workspace}
					f.engine.Queue.Branches.SetWorkerWorkspaceManager(deleted)
					w := f.newLaneWorker()
					lanes := w.useRecords(workerrecords.New(database))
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
							Workspace: deleted, Lanes: lanes, DataDir: f.dataRoot,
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
}

func (e *contextExecutor) Execute(ctx context.Context, task api.WorkerTask, _ worker.WorkerRunContext) (api.WorkerResult, error) {
	e.attempt++
	var err error
	enrich := func() {
		_, err = e.service.Enrich(workercontext.WithJob(ctx, task.ID), &api.Session{ID: "child", ParentSessionID: "coord"}, tools.ToolContext{})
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

type settledRounds chan struct{}

func (settledRounds) OnWorkerComplete(context.Context, string, api.WorkerResult) error { return nil }
func (settledRounds) OnWorkerFailed(context.Context, string, error) error              { return nil }
func (s settledRounds) OnOutcomeDelivered(context.Context, api.WorkerTask)             { close(s) }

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
				settled := make(settledRounds)
				poller := worker.NewLocalWorkerPoller(queue, executor, worker.DefaultWorkersConfig(), settled)

				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan error, 1)
				go func() { done <- poller.Run(ctx) }()
				<-settled
				cancel()
				<-done
				task, _ := queue.Get(id)
				if !testdbfixture.IsArmedFailure(executor.failed) || task.Status != api.WorkerStatusComplete || executor.attempt != 2 {
					t.Fatalf("round is %s after %d attempts, the first answered %v", task.Status, executor.attempt, executor.failed)
				}
			})
		}
	}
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
					// A result that waits for a decision can still be opened after the next start, also once its
					// space was reclaimed. Any other workspace that a failed read left behind goes then, and its
					// changes move.
					f.boot()
					f.reconcile()
					if got.MergeStatus == api.WorkerMergeStatusPending {
						if report, err := branchretention.ReclaimSealed(t.Context(), f.engine.BranchRetentionDeps()); err != nil || report.EvictedIdle+report.EvictedBudget != 1 {
							t.Fatalf("reclaim: %+v, %v", report, err)
						}
						_, lease, _, err := f.engine.Queue.Branches.EnsureWorkerBranch(t.Context(), task.ID)
						testutil.FailErr(t, "open the undecided result", err)
						defer lease.Release()
					} else if _, err := os.Lstat(task.WorkspaceRoot); err == nil {
						t.Fatalf("the workspace of a round with merge status %q stays", got.MergeStatus)
					}
					if kept := f.keptChange(task, "app.txt"); kept != edit {
						t.Fatalf("kept %q after the next start", kept)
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
