package workerruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// errSimulatedCrash stops a test's in-process work at a chosen boundary. Abandoning the objects
// without releasing them is process-crash evidence, not proof of physical power-loss behavior.
var errSimulatedCrash = errors.New("simulated process crash")

const fixtureRootID = "root-id"

var primaryPath = layeredfs.QualifiedPath{RootID: fixtureRootID, Rel: "app.txt"}

// connectionScript is the recovery the adapter contract would run against a real kernel. It
// checks the branch tree still exists when it is asked, which proves settlement came first.
type connectionScript struct {
	mu          sync.Mutex
	disposition adapter.ConnectionDisposition
	settled     []string
	onSettle    func(adapter.RecordedConnection)
	onContext   func(context.Context)
}

func (s *connectionScript) SettleRecordedConnection(ctx context.Context, rec adapter.RecordedConnection) (adapter.ConnectionSettlement, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settled = append(s.settled, rec.ViewID)
	if s.onContext != nil {
		s.onContext(ctx)
		if err := ctx.Err(); err != nil {
			return adapter.ConnectionSettlement{}, err
		}
	}
	if s.onSettle != nil {
		s.onSettle(rec)
	}
	return adapter.ConnectionSettlement{Disposition: s.disposition, Diagnostic: "scripted"}, nil
}

func (s *connectionScript) set(d adapter.ConnectionDisposition) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.disposition = d
}

func (s *connectionScript) calls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.settled...)
}

// engineFixture is one installation on disk; boot constructs a fresh engine process's objects
// over it, sharing nothing in memory with the one before.
type engineFixture struct {
	t         *testing.T
	database  *db.Store
	stateRoot string
	dataRoot  string
	project   string
	script    *connectionScript
	// coordinator is the session that jobs are queued for; without one, nobody gets their results.
	coordinator string
	writeHook   func(dir, name string, raw []byte) error
	faults      recovery.FaultInjector
	engine      *Runtime
	git         *privategit.Manager
	// bound is the selector whose adapters hold the running engine's views.
	bound   *adapter.Selector
	mounted bool
	// selector is the next boot's workspace selector; nil means this host's unenforced selector.
	selector   *adapter.Selector
	filesystem workspace.Filesystem
}

func newEngineFixture(t *testing.T) *engineFixture {
	t.Helper()
	return newEngineFixtureOn(t, testdbfixture.Open(t, "store.db"))
}

func newEngineFixtureOn(t *testing.T, database *db.Store) *engineFixture {
	t.Helper()
	return newEngineFixtureAt(t, database, t.TempDir())
}

func newEngineFixtureAt(t *testing.T, database *db.Store, project string) *engineFixture {
	t.Helper()
	testutil.FailErr(t, "seed app", os.WriteFile(filepath.Join(project, "app.txt"), []byte("trunk\n"), 0o644))
	testutil.FailErr(t, "seed keep", os.WriteFile(filepath.Join(project, "keep.txt"), []byte("keep\n"), 0o644))
	testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, "root-id", project)
	f := &engineFixture{
		t: t, database: database, project: project,
		stateRoot: testbaseline.DataDir(t, database),
		dataRoot:  testbaseline.DataDir(t, database),
		script:    &connectionScript{disposition: adapter.ConnectionAbsent},
	}
	f.boot()
	return f
}

func (f *engineFixture) boot() *Runtime {
	f.t.Helper()
	engine := New(f.database, nil, worker.WorkersConfig{})
	engine.BranchRoot = enginepaths.WorkerBranchesRootUnder(f.dataRoot)
	root := enginepaths.WorkerRecoveryRootUnder(f.stateRoot)
	store, err := checkpoint.NewStore(filepath.Join(root, "checkpoints"))
	testutil.FailErr(f.t, "open checkpoint store", err)
	f.git, err = workspace.OpenPrivateGit(engine.BranchRoot)
	testutil.FailErr(f.t, "open worker repositories", err)
	coordinator, err := recovery.NewCoordinator(recovery.CoordinatorConfig{
		GitManager: f.git, GitStore: f.git.Store(),
		RootDir: filepath.Join(root, "state"), CheckpointStore: store, CurrentBootID: "test-boot",
		ProcessCtrl:     recovery.RecordedProcessController{},
		MountReconciler: recovery.ConnectionReconciler{Recoveries: map[adapter.AdapterID]adapter.ConnectionRecovery{adapter.AdapterFUSELinux: f.script}},
		WriteHook:       f.writeHook,
		FaultInjector:   f.faults,
	})
	testutil.FailErr(f.t, "open coordinator", err)
	engine.Recovery = coordinator
	f.engine = engine
	f.bindWorkspace(f.selector)
	engine.Queue.Branches.SetBaselineStore(sourceledger.New(f.database, filepath.Join(f.dataRoot, "source-content"), sourceledger.Timing{}).Baselines)
	return engine
}

// bindWorkspace gives the running engine a workspace manager that chooses adapters with selector.
func (f *engineFixture) bindWorkspace(selector *adapter.Selector) {
	if selector == nil {
		selector = platform.NewSelector(platform.Config{})
	}
	f.bound = selector
	f.mounted = false
	f.engine.Workspace = workspace.NewManager(f.engine.BranchRoot, selector, f.filesystem).WithPrivateGit(f.git).WithRecovery(f.engine.Recovery)
	f.engine.Queue.Branches.SetWorkerWorkspaceManager(f.engine.Workspace)
}

// mountedSelector makes the ordinary claim path prepare a mounted view without a kernel mount.
func mountedSelector() *adapter.Selector {
	mounted := adaptertest.NewMounted(adaptertest.MountedConfig{
		AdapterID: adapter.AdapterFUSELinux, TargetOS: runtime.GOOS,
		MountProbeFn: func(context.Context, string, string) (adapter.ReasonCode, string, error) {
			return adapter.ReasonNone, "", nil
		},
		MountViewFn: func(context.Context, string, []adapter.PreparedRoot) error { return nil },
	})
	selector := adapter.NewSelector(runtime.GOOS, mounted, mounted, adapter.NewEagerCopyAdapter())
	selector.BudgetFor = adaptertest.ZeroBudget
	selector.Confinement = fixtureConfinement{}
	return selector
}

// claimMountedWorker enters through the real queue and claim path and records the adapter's
// connection identity the way a platform adapter does, with its server already gone.
func (f *engineFixture) claimMountedWorker() *api.WorkerTask {
	f.t.Helper()
	ctx := f.t.Context()
	if !f.mounted {
		f.bindWorkspace(mountedSelector())
		_, err := f.engine.Workspace.RecoverWorkerViews(ctx)
		testutil.FailErr(f.t, "recover before claiming", err)
		f.mounted = true
	}
	id, err := f.engine.Queue.Enqueue(ctx, api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, ParentSessionID: f.coordinator, WorkspacePath: f.project, WorkspaceRootID: "root-id",
		Scope:     &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}},
		AgentType: "implementer", Prompt: "Change app.txt", Brief: "Change app.txt",
	})
	testutil.FailErr(f.t, "enqueue", err)
	claimed, err := f.engine.Queue.ClaimNext(ctx, worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(f.t, "claim next", err)
	claimed, err = f.engine.Queue.Branches.ClaimWorkerBranch(ctx, claimed.ID)
	testutil.FailErr(f.t, "claim branch", err)
	if claimed.ID != id || claimed.WorkspaceRoot == "" {
		f.t.Fatalf("claimed %+v", claimed)
	}
	view := f.liveView(claimed.WorkspaceRoot)
	testutil.FailErr(f.t, "record connection", adapter.WriteRecordedConnection(
		view.RuntimeViewDir,
		adapter.RecordedConnection{
			AdapterID: adapter.AdapterFUSELinux, ViewID: claimed.ID, RootID: fixtureRootID, MountPath: claimed.WorkspaceRoot,
			FSName: "lycaon-" + claimed.ID + "-" + fixtureRootID, DevMajorMinor: "0:999", Server: adapter.ProcessIdentity{PID: 1 << 30, Started: 1},
		}))
	return claimed
}

func (f *engineFixture) liveView(root string) *adapter.PreparedView {
	f.t.Helper()
	state, readErr := workspace.BranchWorkspaceState(root)
	if readErr != nil || state.Availability != workspace.BranchPresent {
		f.t.Fatalf("no workspace state for %s", root)
	}
	view, ok := adaptertest.LiveView(f.bound, state.Identity.ViewID)
	if !ok {
		f.t.Fatalf("no registered view for %s", root)
	}
	return view
}

// publish captures view as a complete checkpoint, journaled as production publication is.
func (f *engineFixture) publish(task *api.WorkerTask, view *adapter.PreparedView, checkpointID string) {
	f.t.Helper()
	journalFromBranch(f, task)
	publisher := f.publisher(task, view)
	_, err := publisher.Publish(f.t.Context(), checkpoint.PublishRequest{CheckpointID: checkpointID})
	testutil.FailErr(f.t, "publish", err)
	testutil.FailErr(f.t, "record publication", f.engine.Recovery.RecordTransition(task.ID, view.ViewID, recovery.PhasePublication, recovery.StateCommitted, checkpointID, "publish", nil, false))
	metaDir := enginepaths.MetaDirForBranchRoot(task.WorkspaceRoot)
	meta, err := workspace.LoadJobMeta(metaDir)
	testutil.FailErr(f.t, "read the branch's record", err)
	meta.LastPublishedCheckpointID, meta.CheckpointStoreDir = checkpointID, checkpointStore(f).RootDir()
	testutil.FailErr(f.t, "name the checkpoint in the branch's record", workspace.WriteJobMeta(metaDir, meta))
}

func (f *engineFixture) publisher(task *api.WorkerTask, view *adapter.PreparedView) *checkpoint.Publisher {
	f.t.Helper()
	publisher, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		Core: view.Core, Store: checkpointStore(f), WorkerID: task.ID, TaskID: task.ID,
		ProjectID: task.ProjectID, SourceGeneration: "1",
		SelectedRoots: []layeredfs.RootSpec{{ID: fixtureRootID, Label: fixtureRootID, TrunkPath: f.project, IsPrimary: true}},
		Callbacks: checkpoint.BarrierCallbacks{
			CommitRetention: func(ctx context.Context, id string, blobs, git []string) error {
				return f.engine.Recovery.CommitCheckpointRetention(ctx, task.ID, id, blobs, git, nil)
			},
		},
	})
	testutil.FailErr(f.t, "new publisher", err)
	return publisher
}

func checkpointStore(f *engineFixture) *checkpoint.Store {
	f.t.Helper()
	store, err := checkpoint.NewStore(filepath.Join(enginepaths.WorkerRecoveryRootUnder(f.stateRoot), "checkpoints"))
	testutil.FailErr(f.t, "open checkpoint store", err)
	return store
}

// journalFromBranch gives the worker a journal from its durable records, as startup would.
func journalFromBranch(f *engineFixture, task *api.WorkerTask) {
	f.t.Helper()
	if _, err := f.engine.Recovery.LoadWorkerJournal(task.ID); err == nil {
		return
	}
	testutil.FailErr(f.t, "adopt view", f.engine.Recovery.AdoptRecordedView(recovery.RecordedView{
		WorkerID: task.ID, ViewID: task.ID, TaskID: task.ID, ProjectID: task.ProjectID,
		AdapterID: adapter.AdapterFUSELinux, Mounted: true, BackingDir: f.liveView(task.WorkspaceRoot).BackingDir,
		RuntimeViewDir: f.liveView(task.WorkspaceRoot).RuntimeViewDir,
	}))
}

func (f *engineFixture) readBranch(root, rel string) string {
	f.t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, rel))
	testutil.FailErr(f.t, "read branch "+rel, err)
	return string(raw)
}

func mutate(t *testing.T, view *adapter.PreparedView, content string) {
	t.Helper()
	_, err := view.Core.WriteFile(primaryPath, []byte(content), 0o644)
	testutil.FailErr(t, "write through view", err)
}

// claimDefaultWorker takes the ordinary claim path with this host's default selection.
func (f *engineFixture) claimDefaultWorker() *api.WorkerTask {
	f.t.Helper()
	claimed, err := f.engine.Queue.Branches.ClaimWorkerBranch(f.t.Context(), f.claimJob().ID)
	testutil.FailErr(f.t, "claim branch", err)
	return claimed
}

func (f *engineFixture) claimJob() *api.WorkerTask {
	f.t.Helper()
	ctx := f.t.Context()
	_, err := f.engine.Queue.Enqueue(ctx, api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, WorkspacePath: f.project, WorkspaceRootID: "root-id",
		Scope:     &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}},
		AgentType: "implementer", Prompt: "Change app.txt", Brief: "Change app.txt",
	})
	testutil.FailErr(f.t, "enqueue", err)
	claimed, err := f.engine.Queue.ClaimNext(ctx, worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(f.t, "claim next", err)
	return claimed
}

// fixtureConfinement stands in for enforcement around the fixture adapter. These tests exercise
// recovery ordering, not denial.
type fixtureConfinement struct{}

func (fixtureConfinement) Available(context.Context, adapter.ProbeConfig) error    { return nil }
func (fixtureConfinement) VerifyView(context.Context, *adapter.PreparedView) error { return nil }
