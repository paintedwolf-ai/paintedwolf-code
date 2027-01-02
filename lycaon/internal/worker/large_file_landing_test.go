package worker

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

type largeFileLandingFixture struct {
	t          *testing.T
	projectDir string
	branchDir  string
	taskID     string
	service    *MergeService
	queue      *SQLTaskQueue
	task       *api.WorkerTask
	baseline   string
}

func newLargeFileLandingFixture(t *testing.T, initial []byte, mode os.FileMode) *largeFileLandingFixture {
	t.Helper()
	ctx := t.Context()
	projectDir := t.TempDir()
	testutil.FailErr(t, "seed large file", os.WriteFile(filepath.Join(projectDir, "large.bin"), initial, mode))
	testutil.FailErr(t, "seed note", os.WriteFile(filepath.Join(projectDir, "note.txt"), []byte("start\n"), 0o644))

	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, "root-id", projectDir)
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	projects := project.NewSQLRegistry(database)
	p, err := projects.Get(ctx, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "load project", err)

	dataDir := testbaseline.DataDir(t, database)
	selector := platform.NewSelector(platform.Config{})
	selector.BudgetFor = func(class adapter.BudgetClass) adapter.BudgetFact {
		return adapter.BudgetFact{Class: class, Limit: 64 << 20, EntryCost: 1}
	}
	selector.Confinement = nil
	services := NewSQLServices(database, 4)
	queue := services.Queue
	ledger := sourceledger.New(database, filepath.Join(dataDir, "source-content"), sourceledger.Timing{})
	t.Cleanup(func() { _ = ledger.Snapshots.Close() })
	queue.Branches.SetBaselineStore(ledger.Baselines)
	queue.Branches.SetWorkerWorkspaceManager(workspace.NewManager(filepath.Join(dataDir, "worker-branches"), selector, workspace.Filesystem{}))

	task := api.WorkerTask{
		ParentSessionID: "parent",
		AgentType:       "implementer",
		Prompt:          "edit large file",
		Brief:           "edit large file",
		Scope:           &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}},
	}
	testutil.FailErr(t, "defaults", ApplyEnqueueDefaults(&task, project.ScopeFromToolContext(p.ID, "root-id", project.RootRefsFrom(p), ""), WorkersConfig{}))
	id, err := queue.Enqueue(ctx, task)
	testutil.FailErr(t, "enqueue", err)
	next, err := queue.ClaimNext(ctx, ClaimRequest{ProjectID: p.ID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim", err)
	running, err := queue.Branches.ClaimWorkerBranch(ctx, id)
	testutil.FailErr(t, "claim branch", err)
	running.ClaimToken = next.ClaimToken
	if running.WorkspaceBaselinePath == "" {
		t.Fatal("expected a workspace baseline manifest for the worker branch")
	}

	service := &MergeService{
		Queue:    queue.reads,
		Branches: queue.Branches,
		Store:    services.Promotions,
		DataDir:  dataDir,
		Projects: projects,
		SessionRoots: func(ctx context.Context, _ string) ([]projectroot.RootRef, error) {
			loaded, err := projects.Get(ctx, p.ID)
			if err != nil {
				return nil, err
			}
			return project.RootRefsFrom(loaded), nil
		},
	}

	return &largeFileLandingFixture{
		t:          t,
		projectDir: projectDir,
		branchDir:  running.WorkspaceRoot,
		taskID:     id,
		service:    service,
		queue:      queue,
		task:       running,
		baseline:   running.WorkspaceBaselinePath,
	}
}

func (f *largeFileLandingFixture) complete() {
	f.t.Helper()
	won, err := f.queue.Complete(f.t.Context(), f.task, api.WorkerResult{Status: "complete"})
	if err != nil || !won {
		f.t.Fatalf("complete: won=%v err=%v", won, err)
	}
}

func TestLargeFileLandingDecidesByDigest(t *testing.T) {
	size := workspacebaseline.MaxContentBytes + 1
	baseBytes := bytes.Repeat([]byte("A"), size)
	workerBytes := bytes.Repeat([]byte("W"), size)
	projectBytes := bytes.Repeat([]byte("P"), size)
	sameBytes := bytes.Repeat([]byte("S"), size)

	t.Run("changed by worker only", func(t *testing.T) {
		f := newLargeFileLandingFixture(t, baseBytes, 0o644)
		testutil.FailErr(t, "worker edit", os.WriteFile(filepath.Join(f.branchDir, "large.bin"), workerBytes, 0o644))
		f.complete()

		res, err := f.service.PromoteOverlay(t.Context(), "parent", f.taskID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote", err)
		if res.Status != api.WorkerMergeStatusMerged || len(res.Conflicts) != 0 {
			t.Fatalf("promote = %+v, want clean merge", res)
		}
		got, err := os.ReadFile(filepath.Join(f.projectDir, "large.bin"))
		testutil.FailErr(t, "read landed", err)
		if !bytes.Equal(got, workerBytes) {
			t.Fatalf("project file did not receive worker bytes (len=%d)", len(got))
		}
	})

	t.Run("deleted by worker only", func(t *testing.T) {
		f := newLargeFileLandingFixture(t, baseBytes, 0o644)
		testutil.FailErr(t, "worker delete", os.Remove(filepath.Join(f.branchDir, "large.bin")))
		f.complete()

		res, err := f.service.PromoteOverlay(t.Context(), "parent", f.taskID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote", err)
		if res.Status != api.WorkerMergeStatusMerged || len(res.Conflicts) != 0 {
			t.Fatalf("promote = %+v, want clean delete", res)
		}
		if _, err := os.Stat(filepath.Join(f.projectDir, "large.bin")); !os.IsNotExist(err) {
			t.Fatalf("expected large.bin deleted, stat err = %v", err)
		}
	})

	t.Run("changed by project only", func(t *testing.T) {
		f := newLargeFileLandingFixture(t, baseBytes, 0o644)
		testutil.FailErr(t, "project edit", os.WriteFile(filepath.Join(f.projectDir, "large.bin"), projectBytes, 0o644))
		testutil.FailErr(t, "worker note edit", os.WriteFile(filepath.Join(f.branchDir, "note.txt"), []byte("done\n"), 0o644))
		f.complete()

		stored, found := f.queue.reads.Get(f.taskID)
		if !found {
			t.Fatal("stored task missing")
		}
		assessment, err := AssessPromotePaths3Way(t.Context(), f.service, ChatResults{SessionID: "parent"}, stored, []string{"large.bin", "note.txt"})
		testutil.FailErr(t, "assess", err)
		if len(assessment.Conflicts) != 0 {
			t.Fatalf("conflicts = %+v, want none when only project changed large.bin", assessment.Conflicts)
		}

		res, err := f.service.PromoteOverlay(t.Context(), "parent", f.taskID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote", err)
		if res.Status != api.WorkerMergeStatusMerged || len(res.Conflicts) != 0 {
			t.Fatalf("promote = %+v, want clean merge", res)
		}
		got, err := os.ReadFile(filepath.Join(f.projectDir, "large.bin"))
		testutil.FailErr(t, "read project", err)
		if !bytes.Equal(got, projectBytes) {
			t.Fatalf("project version was not preserved")
		}
	})

	t.Run("both changed", func(t *testing.T) {
		f := newLargeFileLandingFixture(t, baseBytes, 0o644)
		testutil.FailErr(t, "project edit", os.WriteFile(filepath.Join(f.projectDir, "large.bin"), projectBytes, 0o644))
		testutil.FailErr(t, "worker edit", os.WriteFile(filepath.Join(f.branchDir, "large.bin"), workerBytes, 0o644))
		f.complete()

		stored, found := f.queue.reads.Get(f.taskID)
		if !found {
			t.Fatal("stored task missing")
		}
		assessment, err := AssessPromotePaths3Way(t.Context(), f.service, ChatResults{SessionID: "parent"}, stored, []string{"large.bin"})
		testutil.FailErr(t, "assess", err)
		if len(assessment.Conflicts) != 1 {
			t.Fatalf("conflicts = %+v, want 1 conflict", assessment.Conflicts)
		}
		if len(assessment.Conflicts[0].why) == 0 || assessment.Conflicts[0].why[0] != (conflictWhy{Cause: CauseBaseTooLarge}) {
			t.Fatalf("why = %+v, want %+v", assessment.Conflicts[0].why, conflictWhy{Cause: CauseBaseTooLarge})
		}

		res, err := f.service.PromoteOverlay(t.Context(), "parent", f.taskID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote", err)
		if res.Status != api.WorkerMergeStatusConflict || len(res.Conflicts) != 1 {
			t.Fatalf("promote = %+v, want conflict", res)
		}
		got, err := os.ReadFile(filepath.Join(f.projectDir, "large.bin"))
		testutil.FailErr(t, "read project", err)
		if !bytes.Equal(got, projectBytes) {
			t.Fatalf("project version should remain untouched on conflict")
		}
	})

	t.Run("both the same", func(t *testing.T) {
		f := newLargeFileLandingFixture(t, baseBytes, 0o644)
		testutil.FailErr(t, "project edit", os.WriteFile(filepath.Join(f.projectDir, "large.bin"), sameBytes, 0o644))
		testutil.FailErr(t, "worker edit", os.WriteFile(filepath.Join(f.branchDir, "large.bin"), sameBytes, 0o644))
		f.complete()

		res, err := f.service.PromoteOverlay(t.Context(), "parent", f.taskID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote", err)
		if res.Status != api.WorkerMergeStatusMerged || len(res.Conflicts) != 0 {
			t.Fatalf("promote = %+v, want clean merge", res)
		}
		got, err := os.ReadFile(filepath.Join(f.projectDir, "large.bin"))
		testutil.FailErr(t, "read project", err)
		if !bytes.Equal(got, sameBytes) {
			t.Fatalf("project bytes mismatch")
		}
	})

	t.Run("mode only", func(t *testing.T) {
		f := newLargeFileLandingFixture(t, baseBytes, 0o644)
		testutil.FailErr(t, "worker chmod", os.Chmod(filepath.Join(f.branchDir, "large.bin"), 0o755))
		f.complete()

		res, err := f.service.PromoteOverlay(t.Context(), "parent", f.taskID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote", err)
		if res.Status != api.WorkerMergeStatusMerged || len(res.Conflicts) != 0 {
			t.Fatalf("promote = %+v, want clean mode landing", res)
		}
		info, err := os.Stat(filepath.Join(f.projectDir, "large.bin"))
		testutil.FailErr(t, "stat project", err)
		if info.Mode().Perm() != 0o755 {
			t.Fatalf("mode = %o, want 0755", info.Mode().Perm())
		}
		got, err := os.ReadFile(filepath.Join(f.projectDir, "large.bin"))
		testutil.FailErr(t, "read project", err)
		if !bytes.Equal(got, baseBytes) {
			t.Fatalf("content changed on mode-only landing")
		}
	})
}
