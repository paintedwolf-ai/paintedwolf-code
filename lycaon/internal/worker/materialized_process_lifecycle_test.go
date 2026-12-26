package worker

import (
	"errors"
	"io/fs"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSmallMaterializedLifecycleAcrossProcessRestart(t *testing.T) {
	runWorkerLifecycleAcrossProcessRestart(t, false, false)
}

func TestSmallMountedLifecycleAcrossProcessRestart(t *testing.T) {
	runWorkerLifecycleAcrossProcessRestart(t, true, false)
}

func TestSmallMaterializedLifecyclePreservesSourceConflict(t *testing.T) {
	runWorkerLifecycleAcrossProcessRestart(t, false, true)
}

// The source conflict on a mounted view runs in full mode; at PR the
// materialized conflict and the mounted restart keep both axes covered.
func TestSmallMountedLifecyclePreservesSourceConflict(t *testing.T) {
	testutil.SkipIfShort(t, "the materialized conflict and mounted restart cover both axes in short mode")
	runWorkerLifecycleAcrossProcessRestart(t, true, true)
}

// Separate processes prevent registries from substituting for durable recovery.
// Process restart does not establish power-loss durability.
func runWorkerLifecycleAcrossProcessRestart(t *testing.T, mounted, sourceConflict bool) {
	t.Helper()
	runWorkerLifecycleOnSource(t, mounted, sourceConflict, func(root string) string { return filepath.Join(root, "source") })
}

// runWorkerLifecycleOnSource runs the lifecycle phases as helper processes of
// this test; source names the source directory and runs only in this process.
func runWorkerLifecycleOnSource(t *testing.T, mounted, sourceConflict bool, source func(root string) string) {
	t.Helper()
	if phase := os.Getenv(envLifecyclePhase); phase != "" {
		runWorkerLifecyclePhase(t, os.Getenv(envLifecycleRoot), phase, mounted, sourceConflict)
		if phase == "prepare" && !t.Failed() {
			// End the process with its published view still live; recovery must repair it.
			os.Exit(0)
		}
		return
	}
	root := t.TempDir()
	sourceDir := source(root)
	executable, err := os.Executable()
	testutil.FailErr(t, "test executable", err)
	for _, phase := range []string{"prepare", "recover-promote"} {
		if phase == "recover-promote" && sourceConflict {
			testutil.FailErr(t, "external source edit after worker exit", os.WriteFile(filepath.Join(sourceDir, "main.go"), []byte("package external\n"), 0o644))
		}
		// The child runs inside this test; a hang in it is this test's hang.
		cmd := osexec.CommandContext(t.Context(), executable, "-test.run=^"+t.Name()+"$", "-test.timeout=0", "-test.v=true")
		cmd.Env = append(os.Environ(), envLifecyclePhase+"="+phase, envLifecycleRoot+"="+root, envLifecycleSource+"="+sourceDir)
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s process failed: %v\n%s", phase, err, output)
		}
	}
}

// The lifecycle's helper processes learn their phase, root and source from these.
const (
	envLifecyclePhase  = "PW_WORKER_LIFECYCLE_PHASE"
	envLifecycleRoot   = "PW_WORKER_LIFECYCLE_ROOT"
	envLifecycleSource = "PW_WORKER_LIFECYCLE_SOURCE"
)

// sourceOutageRetry runs between recovery and promotion; outage tests replace it.
var sourceOutageRetry = func(*testing.T, *MergeService, *api.WorkerTask, string) {}

func runWorkerLifecyclePhase(t *testing.T, root, phase string, mounted, sourceConflict bool) {
	t.Helper()
	started := time.Now()
	trace := func(step string) { t.Logf("lifecycle phase=%s step=%s elapsed=%s", phase, step, time.Since(started)) }
	trace("start")
	if root == "" {
		t.Fatal("missing isolated lifecycle root")
	}
	database := testdbfixture.OpenPath(t, filepath.Join(root, "store.db"))
	source := os.Getenv(envLifecycleSource)
	if source == "" {
		t.Fatal("missing lifecycle source path")
	}
	branches := filepath.Join(testbaseline.DataDir(t, database), "worker-branches")
	gitManager, err := workspace.OpenPrivateGit(branches)
	testutil.FailErr(t, "open private Git", err)
	selector := platform.NewSelector(platform.Config{})
	selector.BudgetFor = func(class adapter.BudgetClass) adapter.BudgetFact {
		return adapter.BudgetFact{Class: class, Limit: 1 << 20, EntryCost: 1}
	}
	if mounted {
		admissiontest.Enable(t)
		t.Setenv("LYCAON_CONFIG_DIR", filepath.Dir(branches))
		selector = workspace.HostSelector()
		selector.BudgetFor = adaptertest.ZeroBudget
	}
	recoveryRoot := filepath.Join(branches, ".adapter", "recovery")
	checkpointStore, err := checkpoint.NewStore(filepath.Join(recoveryRoot, "checkpoints"))
	testutil.FailErr(t, "open durable checkpoint store", err)
	boot, ok := osprocess.BootID()
	if !ok {
		t.Fatal("boot identity unavailable")
	}
	coordinator, err := recovery.NewCoordinator(recovery.CoordinatorConfig{
		RootDir: recoveryRoot, CheckpointStore: checkpointStore, CurrentBootID: boot,
		GitStore: gitManager.Store(), GitManager: gitManager,
		ProcessCtrl:     recovery.RecordedProcessController{},
		MountReconciler: recovery.ConnectionReconciler{Recoveries: platform.ConnectionRecoveries()},
	})
	testutil.FailErr(t, "open recovery coordinator", err)
	manager := workspace.NewManager(branches, selector, workspace.Filesystem{}).WithPrivateGit(gitManager).WithRecovery(coordinator)
	queueServices := NewSQLServices(database, 4)
	queue := queueServices.Queue
	queue.Branches.SetBaselineStore(sourceledger.New(database, filepath.Join(root, "source-content"), sourceledger.Timing{}).Baselines)
	queue.Branches.SetWorkerWorkspaceManager(manager)
	fixture := &layeredWorkerFixture{db: database, queue: queue, manager: manager, source: source, branches: branches}
	if phase == "prepare" {
		runPrepareLifecyclePhase(t, fixture, root, mounted, trace)
		return
	}
	if phase != "recover-promote" {
		t.Fatalf("unknown phase %q", phase)
	}
	raw, err := os.ReadFile(filepath.Join(root, "phase.txt"))
	testutil.FailErr(t, "read phase receipt", err)
	fields := strings.Fields(string(raw))
	if len(fields) != 2 {
		t.Fatalf("invalid phase receipt: %q", raw)
	}
	trace("recovery-start")
	reports, err := manager.RecoverWorkerViews(t.Context())
	trace("recovery-returned")
	testutil.FailErr(t, "recover worker views in fresh process", err)
	recoveredCheckpoint := ""
	for _, report := range reports {
		if report.WorkerID != fields[0] {
			continue
		}
		if report.Err != nil || report.Disposition != recovery.RuntimeSettled {
			t.Fatalf("worker recovery did not settle: %+v", report)
		}
		recoveredCheckpoint = report.CheckpointID
	}
	if recoveredCheckpoint == "" {
		t.Fatalf("recovery did not report the recorded worker checkpoint: %+v", reports)
	}
	task, ok := queue.reads.Get(fields[0])
	if !ok {
		t.Fatal("restart lost worker")
	}
	task, lease, _, err := queue.Branches.EnsureWorkerBranch(t.Context(), fields[0])
	testutil.FailErr(t, "lease recovered worker branch", err)
	cleaned := false
	t.Cleanup(func() {
		lease.Release()
		if !cleaned {
			testutil.FailErr(t, "cleanup failed lifecycle", manager.DestroyWorkerWorkspace(t.Context(), &workspace.Binding{ID: task.ID, Root: task.WorkspaceRoot}))
		}
	})
	assertFileHolds(t, filepath.Join(task.WorkspaceRoot, "main.go"), "package worker\n")
	if got := strings.TrimSpace(gittest.Run(t, task.WorkspaceRoot, "rev-parse", "HEAD")); got != fields[1] {
		t.Fatalf("restart changed worker Git history: got %s want %s", got, fields[1])
	}
	store, manifest, published, err := session.OpenTaskCheckpointStore(t.Context(), task, "")
	testutil.FailErr(t, "reopen checkpoint", err)
	if !published || manifest.CheckpointID != recoveredCheckpoint || len(manifest.Entries) != 1 {
		t.Fatalf("restart lost checkpoint: %+v", manifest)
	}
	base, err := store.ReadBlob(manifest.Entries[0].Base.SHA256)
	testutil.FailErr(t, "read retained merge base", err)
	if string(base) != "package main\n" {
		t.Fatalf("retained base = %q", base)
	}
	service := &MergeService{Queue: queue.reads, Branches: queue.Branches, Store: queueServices.Promotions, DataDir: testbaseline.DataDir(t, database), Workspace: manager}
	testutil.FailErr(t, "recover merge transactions", service.RecoverOrphanedMergeApplies(t.Context()))
	if sourceConflict {
		assertRecoveredSourceConflict(t, service, task, source, manifest.CheckpointID, fields[1])
	}
	trace("source-outage-start")
	sourceOutageRetry(t, service, task, source)
	trace("source-ready-promotion-start")
	result, err := service.PromoteOverlay(t.Context(), "", task.ID, api.PromoteOverlayInput{})
	trace("promotion-returned")
	testutil.FailErr(t, "promote recovered checkpoint", err)
	if result.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("promotion = %+v", result)
	}
	assertFileHolds(t, filepath.Join(source, "main.go"), "package worker\n")
	trace("post-promote-source-verified")
	lease.Release()
	if mounted {
		j, err := coordinator.LoadWorkerJournal(task.ID)
		testutil.FailErr(t, "inspect worker journal", err)
		t.Logf("storage %s view %s", j.BackingDir, j.ViewID)
		for _, dir := range []string{"working", "journal"} {
			names, err := os.ReadDir(filepath.Join(j.BackingDir, dir))
			testutil.FailErr(t, "read storage", err)
			for _, name := range names {
				p, err := os.ReadFile(filepath.Join(j.BackingDir, dir, name.Name()))
				testutil.FailErr(t, "open working record", err)
				t.Logf("entry %s %d %.1024q", name.Name(), len(p), p)
			}
		}
	}
	trace("cleanup-destroy-start")
	testutil.FailErr(t, "cleanup worker", manager.DestroyWorkerWorkspace(t.Context(), &workspace.Binding{ID: task.ID, Root: task.WorkspaceRoot}))
	trace("cleanup-destroy-returned")
	cleaned = true
	if _, err := os.Stat(task.WorkspaceRoot); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("cleanup retained worker tree: %v", err)
	}
	assertFileHolds(t, filepath.Join(source, "main.go"), "package worker\n")
	trace("complete")
}

// runPrepareLifecyclePhase claims a worker over the lifecycle source, commits a change in it and
// completes it with a published checkpoint, leaving a receipt for the next process.
func runPrepareLifecyclePhase(t *testing.T, fixture *layeredWorkerFixture, root string, mounted bool, trace func(string)) {
	t.Helper()
	source := fixture.source
	prepareLifecycleSource(t, source)
	testdbseed.InsertProjectRootWithID(t, fixture.db, testdbseed.DefaultProjectID, "root-id", source)
	trace("claim-start")
	task := fixture.claim(t)
	trace("claim-complete")
	snap, ok := workspace.BranchWorkspaceState(task.WorkspaceRoot)
	expected := adapter.PreparationMaterialized
	if mounted {
		expected = adapter.PreparationMounted
	}
	if !ok || snap.Adapter.PreparationKind != expected {
		t.Fatalf("worker preparation = %s, want %s", snap.Adapter.PreparationKind, expected)
	}
	testutil.FailErr(t, "edit worker", os.WriteFile(filepath.Join(task.WorkspaceRoot, "main.go"), []byte("package worker\n"), 0o644))
	gittest.Run(t, task.WorkspaceRoot, "add", "main.go")
	gittest.Run(t, task.WorkspaceRoot, "commit", "-m", "worker commit")
	commit := strings.TrimSpace(gittest.Run(t, task.WorkspaceRoot, "rev-parse", "HEAD"))
	trace("git-commit-complete")
	completed := fixture.completeWithChange(t, task, func() {})
	trace("checkpoint-complete")
	_, manifest, published, err := session.OpenTaskCheckpointStore(t.Context(), completed, "")
	testutil.FailErr(t, "checkpoint", err)
	if !published || manifest.WorkerID != task.ID {
		t.Fatal("completion published no checkpoint")
	}
	assertFileHolds(t, filepath.Join(source, "main.go"), "package main\n")
	testutil.FailErr(t, "persist phase receipt", os.WriteFile(filepath.Join(root, "phase.txt"), []byte(task.ID+"\n"+commit+"\n"), 0o600))
}

// prepareLifecycleSource seeds the source repository.
func prepareLifecycleSource(t *testing.T, source string) {
	t.Helper()
	testutil.FailErr(t, "source directory", os.MkdirAll(source, 0o755))
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(source, "main.go"), []byte("package main\n"), 0o644))
	gittest.InitCommit(t, source, "initial")
}
