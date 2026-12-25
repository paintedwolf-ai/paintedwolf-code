package workerruntime

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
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

var notesPath = layeredfs.QualifiedPath{RootID: fixtureRootID, Rel: "notes.txt"}

// roundKind is one way a write job gets its folder.
type roundKind struct {
	lane, mounted bool
	// system mounts through the operating system instead of a stand-in.
	system bool
}

func (k roundKind) selector(unmount func(context.Context, string, string) error) *adapter.Selector {
	if k.system {
		selector := workspace.HostSelector()
		selector.BudgetFor = adaptertest.ZeroBudget
		return selector
	}
	if k.mounted {
		return mountedSelectorReleasing(unmount)
	}
	return nil
}

var roundKinds = map[string]roundKind{
	"lane mounted":    {lane: true, mounted: true},
	"lane copied":     {lane: true},
	"no lane mounted": {mounted: true},
	"no lane copied":  {},
}

// roundHost runs jobs of one kind over engine restarts.
type roundHost struct {
	*engineFixture
	kind     roundKind
	coord    workerrecords.Actor
	workerID string
	// unmount decides whether the next engine can release a mount; nil releases it.
	unmount func(context.Context, string, string) error
}

func newRoundHost(t *testing.T, kind roundKind) *roundHost {
	t.Helper()
	return newRoundHostOver(t, newEngineFixture(t), kind)
}

func newRoundHostOver(t *testing.T, fixture *engineFixture, kind roundKind) *roundHost {
	t.Helper()
	h := &roundHost{engineFixture: fixture, kind: kind,
		coord: workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}}
	h.restart()
	testdbseed.InsertSession(t, h.database, "coord", testdbseed.DefaultProjectID)
	now := timelayout.Format(time.Now().UTC())
	_, err := h.database.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('child', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'implementer', ?, ?, ?, 'coord', NULL)`, testdbseed.DefaultProjectID, now, now, now)
	testutil.FailErr(t, "insert child session", err)
	created, err := h.engine.Records.CreateWorker(t.Context(), h.coord, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{
		Name: "fixer", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child",
	})
	testutil.FailErr(t, "create worker", err)
	h.workerID = created.WorkerID
	return h
}

// restart builds a fresh engine over the installation, wired to its workers' lanes.
func (h *roundHost) restart() {
	h.t.Helper()
	h.selector = h.kind.selector(h.unmount)
	engine := h.boot()
	engine.LaneRoots = engine.Records.OpenLaneRoots
	engine.Queue.Branches.SetWorkerLanes(&worker.WorkerLanes{
		Lanes: workerlane.New(engine.Workspace, engine.Records), Records: engine.Records,
		State: workerlane.NewM14State(engine.Queue), Checkpoints: engine.Recovery,
	})
}

func (h *roundHost) start(jobID string) *api.WorkerTask {
	h.t.Helper()
	claimed := h.instruct(jobID)
	task := h.open(jobID)
	task.ClaimToken = claimed.ClaimToken
	return task
}

// instruct gives the worker a round and claims its job, before any turn runs.
func (h *roundHost) instruct(jobID string) *api.WorkerTask {
	h.t.Helper()
	ctx := h.t.Context()
	_, err := h.engine.Queue.Enqueue(ctx, api.WorkerTask{
		ID: jobID, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
		WorkspacePath: h.project, WorkspaceRootID: fixtureRootID, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
		AgentType: "implementer", Prompt: jobID, Brief: jobID, ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(h.t, "enqueue "+jobID, err)
	if h.kind.lane {
		_, err = h.engine.Records.AdmitRound(ctx, h.coord, workerrecords.Op{ID: "admit-" + jobID}, h.workerID,
			workerrecords.RoundSpec{JobID: jobID, ExecutionTarget: "local"})
		testutil.FailErr(h.t, "admit "+jobID, err)
	}
	claimed, err := h.engine.Queue.ClaimNext(ctx, worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(h.t, "claim "+jobID, err)
	if claimed == nil || claimed.ID != jobID {
		h.t.Fatalf("claimed %+v, want %s", claimed, jobID)
	}
	return claimed
}

// open gives a job its folder.
func (h *roundHost) open(jobID string) *api.WorkerTask {
	h.t.Helper()
	folder, err := h.turn(jobID)
	testutil.FailErr(h.t, "open the folder of "+jobID, err)
	task, ok := h.engine.Queue.Get(jobID)
	if !ok || task.WorkspaceRoot == "" || folder != task.WorkspaceRoot {
		h.t.Fatalf("%s runs in %q, its record names %+v", jobID, folder, task)
	}
	return task
}

// turn names the folder that a turn of the job runs in.
func (h *roundHost) turn(jobID string) (string, error) {
	h.t.Helper()
	turns := workerworkspace.New(nil, nil, func(string) (tools.BranchWorkspace, error) { return nil, nil })
	defer turns.Close()
	turns.SetTasks(h.engine.Queue)
	turns.SetBranches(h.engine.Queue.Branches)
	turn, err := turns.Enrich(workercontext.WithJob(h.t.Context(), jobID), &api.Session{ID: "child", ParentSessionID: "coord"}, tools.ToolContext{})
	return turn.Source.WorkerBranchRoot, err
}

func (h *roundHost) write(task *api.WorkerTask, path layeredfs.QualifiedPath, content string) {
	h.t.Helper()
	if !h.kind.mounted || h.kind.system {
		testutil.FailErr(h.t, "write "+path.Rel, os.WriteFile(filepath.Join(task.WorkspaceRoot, path.Rel), []byte(content), 0o644))
		return
	}
	_, err := h.liveView(task.WorkspaceRoot).Core.WriteFile(path, []byte(content), 0o644)
	testutil.FailErr(h.t, "write "+path.Rel, err)
}

func (h *roundHost) requireFile(task *api.WorkerTask, path layeredfs.QualifiedPath, want string) {
	h.t.Helper()
	var got []byte
	var err error
	if h.kind.mounted && !h.kind.system {
		got, err = h.liveView(task.WorkspaceRoot).Core.ReadFile(path)
	} else {
		got, err = os.ReadFile(filepath.Join(task.WorkspaceRoot, path.Rel))
	}
	if err != nil || string(got) != want {
		h.t.Fatalf("%s = %q %v, want %q", path.Rel, got, err, want)
	}
}

// stop leaves the engine as an exit does: its mounts are recorded and nobody serves them.
func (h *roundHost) stop(task *api.WorkerTask) {
	h.t.Helper()
	if !h.kind.mounted {
		return
	}
	root, view := task.WorkspaceRoot, h.liveView(task.WorkspaceRoot).ViewID
	testutil.FailErr(h.t, "record connection", adapter.WriteRecordedConnection(
		filepath.Join(enginepaths.WorkerBranchesRootUnder(h.stateRoot), ".adapter", filepath.Base(filepath.Dir(root)), view),
		adapter.RecordedConnection{
			AdapterID: adapter.AdapterFUSELinux, ViewID: view, RootID: fixtureRootID, MountPath: root,
			FSName: "lycaon-" + view + "-" + fixtureRootID, DevMajorMinor: "0:999", Server: adapter.ProcessIdentity{PID: 1 << 30, Started: 1},
		}))
}

func (h *roundHost) startAgain() {
	h.t.Helper()
	h.restart()
	testutil.FailErr(h.t, "startup recovery", h.engine.RecoverWorkerViews(h.t.Context()))
}

// finish completes a round and returns the content its result holds for path.
func (h *roundHost) finish(task *api.WorkerTask, path layeredfs.QualifiedPath) string {
	h.t.Helper()
	won, err := h.engine.Queue.Complete(h.t.Context(), task, api.WorkerResult{Status: "complete"})
	if err != nil || !won {
		h.t.Fatalf("complete %s: won=%v err=%v", task.ID, won, err)
	}
	storeDir, id, ok := workspace.BranchCheckpoint(task.WorkspaceRoot)
	if !ok {
		h.t.Fatalf("%s has no result", task.ID)
	}
	store, err := checkpoint.NewStore(storeDir)
	testutil.FailErr(h.t, "open the result's store", err)
	manifest, err := store.LoadManifest(id)
	testutil.FailErr(h.t, "load the result", err)
	for _, entry := range manifest.Entries {
		if entry.Path == path && !entry.Deleted {
			raw, err := store.ReadBlob(entry.Final.SHA256)
			testutil.FailErr(h.t, "read the result's "+path.Rel, err)
			return string(raw)
		}
	}
	return ""
}

// A restart leaves every open round its folder with the newest file in it, and the round finishes.
func TestAnOpenRoundGoesOnAfterARestartWithItsNewestFile(t *testing.T) {
	for name, kind := range roundKinds {
		for _, earlier := range []bool{false, true} {
			if earlier && !kind.lane {
				continue
			}
			label := name + ", first round"
			if earlier {
				label = name + ", later round"
			}
			t.Run(label, func(t *testing.T) {
				h := newRoundHost(t, kind)
				if earlier {
					first := h.start("job-1")
					h.write(first, primaryPath, "first round\n")
					h.finish(first, primaryPath)
				}
				round := h.start("job-2")
				h.write(round, notesPath, "unfinished\n")
				h.stop(round)

				h.startAgain()

				if after, ok := h.engine.Queue.Get(round.ID); !ok || after.Status != api.WorkerStatusRunning {
					t.Fatalf("after the restart the round is %+v", after)
				}
				folders, err := h.engine.Queue.Branches.BranchFolders(t.Context())
				testutil.FailErr(t, "pair folders and jobs", err)
				if jobs := folders[workspace.BranchName(round.WorkspaceRoot)]; len(jobs) == 0 || jobs[len(jobs)-1].ID != round.ID {
					t.Fatalf("the round's folder leads to %+v", jobs)
				}
				again := h.open(round.ID)
				again.ClaimToken = round.ClaimToken
				h.requireFile(again, notesPath, "unfinished\n")
				if earlier {
					h.requireFile(again, primaryPath, "first round\n")
				}
				if got := h.finish(again, notesPath); got != "unfinished\n" {
					t.Fatalf("the result holds %q", got)
				}
			})
		}
	}
}

// A worker between rounds loses its mount to a restart. Its next round still finds what it left.
func TestTheNextRoundAfterARestartFindsTheWorkersFolder(t *testing.T) {
	for name, kind := range roundKinds {
		if !kind.lane {
			continue
		}
		t.Run(name, func(t *testing.T) {
			h := newRoundHost(t, kind)
			first := h.start("job-1")
			h.write(first, primaryPath, "first round\n")
			h.finish(first, primaryPath)
			h.stop(first)

			h.startAgain()

			next := h.start("job-2")
			h.requireFile(next, primaryPath, "first round\n")
		})
	}
}

// A reviewer publishes nothing, so a restart gives it back the sealed result its view started on.
func TestAReviewerSeesItsSubjectAfterARestart(t *testing.T) {
	h := newRoundHost(t, roundKind{lane: true, mounted: true})
	round := h.start("job-1")
	h.write(round, primaryPath, "result\n")
	h.finish(round, primaryPath)
	_, subject, _ := workspace.BranchCheckpoint(round.WorkspaceRoot)
	roots := []projectroot.RootRef{{ID: fixtureRootID, Label: fixtureRootID, Path: h.project, IsPrimary: true}}
	view, _, err := h.engine.Workspace.CreateStackedWorkerBranch(t.Context(), roots, fixtureRootID, "reviewer.1", subject)
	testutil.FailErr(t, "prepare the reviewer's view", err)
	reviewer := &api.WorkerTask{WorkspaceRoot: view.Root}
	h.stop(reviewer)

	h.startAgain()

	rebuilt, err := h.engine.Workspace.RebuildRecoveredBranch(t.Context(), view.Root)
	if err != nil || !rebuilt {
		t.Fatalf("rebuilt=%v err=%v", rebuilt, err)
	}
	h.requireFile(reviewer, primaryPath, "result\n")
}

// Retention may reclaim a finished round's folder unless its worker goes on in it.
func TestRetentionFindsEveryFinishedRoundsFolder(t *testing.T) {
	for name, kind := range roundKinds {
		t.Run(name, func(t *testing.T) {
			h := newRoundHost(t, kind)
			round := h.start("job-1")
			h.write(round, primaryPath, "result\n")
			h.finish(round, primaryPath)
			reclaimable := func() bool {
				t.Helper()
				sealed, err := h.engine.Queue.Branches.SealedBranches(t.Context())
				testutil.FailErr(t, "read the sealed folders", err)
				return sealed[workspace.BranchName(round.WorkspaceRoot)]
			}
			if got := reclaimable(); got == kind.lane {
				t.Fatalf("reclaimable while the worker is open = %v", got)
			}
			if !kind.lane {
				return
			}
			_, err := h.engine.Records.Close(t.Context(), h.coord, workerrecords.Op{ID: "close"}, h.workerID, "done")
			testutil.FailErr(t, "close the worker", err)
			if !reclaimable() {
				t.Fatal("a closed worker's folder is never reclaimed")
			}
		})
	}
}
