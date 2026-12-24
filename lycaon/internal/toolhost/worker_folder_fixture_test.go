package toolhost

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// workerFolder is one worker's folder and the command entry the worker reaches it through.
type workerFolder struct {
	t       *testing.T
	root    string
	program *programtest.Fixture
}

func newWorkerFolder(t *testing.T, mounted bool) *workerFolder {
	t.Helper()
	admissiontest.Enable(t)
	testutil.RequireConfinement(t, confine.Available())
	source, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve source", err)
	testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(source, "main.go"), []byte("package main\n"), 0o644))
	gittest.InitCommit(t, source, "initial")
	gittest.Run(t, source, "config", "user.name", "Person")
	gittest.Run(t, source, "config", "user.email", "person@example.com")

	base := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", base)
	branches := enginepaths.WorkerBranchesRootUnder(base)
	privateGit, err := workspace.OpenPrivateGit(branches)
	testutil.FailErr(t, "open private Git", err)
	program := newWorkerProgramFixture(t, privateGit)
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
	manager := workspace.NewManager(branches, selector, workspace.Filesystem{}).WithRecovery(coordinator).WithPrivateGit(privateGit)
	const job = "job-folder"
	binding, err := manager.CreateWorkerWorkspace(t.Context(), source, job)
	testutil.FailErr(t, "create worker folder", err)
	t.Cleanup(func() {
		testutil.FailErr(t, "destroy worker folder", manager.DestroyWorkerWorkspace(t.Context(), &workspace.Binding{ID: job, Root: binding.Root}))
	})
	if got := binding.Selection.Facts.PreparationKind == adapter.PreparationMounted; got != mounted {
		t.Fatalf("mounted = %t, want %t: %+v", got, mounted, binding.Selection)
	}
	program.Dir = binding.Root
	program.Configure = func(tc *tools.ToolContext) {
		tc.Source.SourceWorkspaceKind, tc.Identity.WorkerJobID = api.SourceWorkspaceKindWorker, job
		tc.Source.WorkerBranchRoot, tc.Source.BranchWorkspace = binding.Root, writeLegWorkspace{}
		tc.Source.WorkerViewBoundary, tc.Source.RecordViewProcess = workspace.BranchViewBoundary(binding.Root), workspace.BranchProcessRecorder(binding.Root)
	}
	return &workerFolder{t: t, root: binding.Root, program: program}
}

func (w *workerFolder) run(source string) string {
	w.t.Helper()
	outcome := callComposedProgram(w.t, w.program, source)
	if outcome.State != api.CommandProgramStateCompleted || len(outcome.BackgroundJobs) > 0 {
		w.t.Fatalf("%s: the command is still running or was stopped: state %s, jobs %+v, stderr %q", source, outcome.State, outcome.BackgroundJobs, outcome.Stderr)
	}
	if outcome.Refusal != nil || outcome.Status != 0 {
		w.t.Fatalf("%s: %+v refusal %+v", source, outcome, outcome.Refusal)
	}
	return outcome.Stdout
}
