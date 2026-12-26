package toolhost

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/testvolume"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// workerFolder is one worker's folder and the command entry the worker reaches it through.
type workerFolder struct {
	t       *testing.T
	name    string
	root    string
	source  map[string]folderEntry
	mounted bool
	manager *workspace.Manager
	program *programtest.Fixture
}

// newWorkerFolder prepares a worker on one source folder, or on several with the first as primary.
func newWorkerFolder(t *testing.T, mounted bool, sourceIDs ...string) *workerFolder {
	t.Helper()
	return workerFolderOn(t, mounted, nil, sourceIDs...)
}

func workerFolderOn(t *testing.T, mounted bool, volume *testvolume.Volume, sourceIDs ...string) *workerFolder {
	t.Helper()
	admissiontest.Enable(t)
	testutil.RequireConfinement(t, confine.Available())
	if len(sourceIDs) == 0 {
		sourceIDs = []string{"r1"}
	}
	sources := make([]projectroot.RootRef, 0, len(sourceIDs))
	for i, id := range sourceIDs {
		dir := t.TempDir()
		if volume != nil {
			dir = volume.Dir(t, id)
		}
		source, err := filepath.EvalSymlinks(dir)
		testutil.FailErr(t, "resolve source", err)
		testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(source, "main.go"), []byte("package main\n"), 0o644))
		if volume == nil {
			gittest.InitCommit(t, source, "initial")
			gittest.Run(t, source, "config", "user.name", "Person")
			gittest.Run(t, source, "config", "user.email", "person@example.com")
		}
		sources = append(sources, projectroot.RootRef{ID: id, Label: id, Path: source, IsPrimary: i == 0})
	}

	base := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", base)
	branches := enginepaths.WorkerBranchesRootUnder(base)
	privateGit, err := workspace.OpenPrivateGit(branches)
	testutil.FailErr(t, "open private Git", err)
	program := newWorkerProgramFixture(t, privateGit)
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load hint config", err)
	program.Runtime.Executor.Rejections.SetRejectFormatter(guidance.NewStaticRejectFormatter(hints))
	selector := platform.NewSelector(platform.Config{})
	if mounted {
		selector = workspace.HostSelector()
		selector.BudgetFor = adaptertest.ZeroBudget
		adaptertest.RequireMount(t, selector)
	}
	records := filepath.Join(branches, ".adapter", "recovery")
	store, err := checkpoint.NewStore(filepath.Join(records, "checkpoints"))
	testutil.FailErr(t, "open checkpoint store", err)
	coordinator, err := recovery.NewCoordinator(recovery.CoordinatorConfig{
		RootDir: records, CheckpointStore: store, GitStore: privateGit.Store(), GitManager: privateGit,
		ProcessCtrl: recovery.RecordedProcessController{},
	})
	testutil.FailErr(t, "open recovery", err)
	fs := workspace.Filesystem{}
	if volume != nil {
		fs.CloneFile = testvolume.CopyAsClone
	}
	manager := workspace.NewManager(branches, selector, fs).WithRecovery(coordinator).WithPrivateGit(privateGit)
	// A worker keeps one folder over its rounds, and each round runs under a job of its own.
	const folder, job = "worker.1", "job-of-a-round"
	binding, layout, err := manager.CreateWorkerBranch(t.Context(), sources, sourceIDs[0], folder)
	testutil.FailErr(t, "create worker folder", err)
	t.Cleanup(func() {
		testutil.FailErr(t, "destroy worker folder", manager.DestroyWorkerWorkspace(t.Context(), &workspace.Binding{ID: folder, Root: binding.Root}))
	})
	if got := binding.Selection.Facts.PreparationKind == adapter.PreparationMounted; got != mounted {
		t.Fatalf("mounted = %t, want %t: %+v", got, mounted, binding.Selection)
	}
	program.Dir = binding.Root
	program.Configure = func(tc *tools.ToolContext) {
		if len(sources) > 1 {
			tc.Source.Roots, tc.Source.ActiveRootID = layout.Roots, sourceIDs[0]
		}
		tc.Source.SourceWorkspaceKind, tc.Identity.WorkerJobID = api.SourceWorkspaceKindWorker, job
		tc.Source.WorkerBranchRoot, tc.Source.BranchWorkspace = binding.Root, writeLegWorkspace{}
		tc.Source.WorkerBranchName = workspace.BranchName(binding.Root)
		tc.Source.WorkerViewBoundary, tc.Source.RecordViewProcess = workspace.BranchViewBoundary(binding.Root), workspace.BranchProcessRecorder(binding.Root)
	}
	w := &workerFolder{t: t, name: folder, root: binding.Root, mounted: mounted, manager: manager, program: program}
	w.source = w.snapshot()
	return w
}

// rebuild seals the worker's folder, takes it away and rebuilds it from the checkpoint.
func (w *workerFolder) rebuild() {
	w.t.Helper()
	if sealed, err := workspace.PublishBranchCheckpoint(w.t.Context(), w.root); err != nil || !sealed {
		w.t.Fatalf("seal the folder: sealed=%t err=%v", sealed, err)
	}
	if w.mounted {
		testutil.FailErr(w.t, "settle the mounted folder", w.manager.SettleBranchRuntime(w.t.Context(), w.name, w.root))
	}
	testutil.FailErr(w.t, "take the folder away", w.manager.EvictWorkerBranch(w.t.Context(), w.root))
	if rebuilt, err := w.manager.RebuildRecoveredBranch(w.t.Context(), w.root, w.name); err != nil || !rebuilt {
		w.t.Fatalf("rebuild the folder: rebuilt=%t err=%v", rebuilt, err)
	}
}

func (w *workerFolder) run(source string) string {
	w.t.Helper()
	outcome, _ := w.program.RunToCompletion(w.t, source)
	if outcome.State != api.CommandProgramStateCompleted || outcome.Refusal != nil || outcome.Status != 0 {
		w.t.Fatalf("%s: status %d, refusal %+v, stderr %q, stdout %q: %+v", source, outcome.Status, outcome.Refusal, outcome.Stderr, outcome.Stdout, outcome)
	}
	return outcome.Stdout
}
