package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/editordoc/editordoctest"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/sourceworkspace"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// A merge can only join the worker's edit to the source's if the checkpoint holds the bytes both
// started from, and a materialized claim hashed none of them.
func TestMaterializedWorkerPromotesThreeWayFromItsPristineBase(t *testing.T) {
	ctx := t.Context()
	source := t.TempDir()
	lines := []string{"one", "two", "three", "four", "five", "six", "seven", "eight", "nine"}
	original := strings.Join(lines, "\n") + "\n"
	testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(source, "notes.txt"), []byte(original), 0o644))
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, "root-id", source)
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	dataDir := testbaseline.DataDir(t, database)
	selector := platform.NewSelector(platform.Config{})
	selector.BudgetFor = func(class adapter.BudgetClass) adapter.BudgetFact {
		return adapter.BudgetFact{Class: class, Limit: 1 << 20, EntryCost: 1}
	}
	selector.Confinement = nil
	manager := workspace.NewManager(filepath.Join(dataDir, "worker-branches"), selector, workspace.Filesystem{})
	queueServices := NewSQLServices(database, 4)
	queue := queueServices.Queue
	queue.Branches.SetBaselineStore(sourceledger.New(database, filepath.Join(dataDir, "source-content"), sourceledger.Timing{}).Baselines)
	queue.Branches.SetWorkerWorkspaceManager(manager)
	id, err := queue.Enqueue(ctx, api.WorkerTask{ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: source, WorkspaceRootID: "root-id",
		Scope:     &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}},
		AgentType: "implementer", Prompt: "edit", Brief: "edit",
	})
	testutil.FailErr(t, "enqueue", err)

	next, err := queue.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim next", err)
	task, err := queue.Branches.ClaimWorkerBranch(ctx, id)
	testutil.FailErr(t, "claim branch", err)
	task.ClaimToken = next.ClaimToken

	worker := append([]string(nil), lines...)
	worker[0] = "ONE"
	testutil.FailErr(t, "worker edit", os.WriteFile(filepath.Join(task.WorkspaceRoot, "notes.txt"), []byte(strings.Join(worker, "\n")+"\n"), 0o644))
	if won, err := queue.Complete(ctx, task, api.WorkerResult{Status: "complete"}); err != nil || !won {
		t.Fatalf("Complete: won=%v err=%v", won, err)
	}
	moved := append([]string(nil), lines...)
	moved[8] = "NINE"
	testutil.FailErr(t, "source moves", os.WriteFile(filepath.Join(source, "notes.txt"), []byte(strings.Join(moved, "\n")+"\n"), 0o644))

	service := &MergeService{Queue: queue.reads, Branches: queue.Branches, Store: queueServices.Promotions, DataDir: dataDir}
	result, err := service.PromoteOverlay(ctx, "parent", id, api.PromoteOverlayInput{})
	testutil.FailErr(t, "promote", err)
	if result.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("promotion = %+v", result)
	}
	merged, err := os.ReadFile(filepath.Join(source, "notes.txt"))
	testutil.FailErr(t, "read merged", err)
	want := append([]string(nil), lines...)
	want[0], want[8] = "ONE", "NINE"
	if string(merged) != strings.Join(want, "\n")+"\n" {
		t.Fatalf("merged = %q", merged)
	}
}

type linkedWorktreePromoteFixture struct {
	primaryDir  string
	worktreeDir string
	adminDir    string
	service     *MergeService
	task        *api.WorkerTask
	jobID       string
	roots       []projectroot.RootRef
}

func setupLinkedWorktreePromoteFixture(t *testing.T, editWorker bool) linkedWorktreePromoteFixture {
	t.Helper()
	ctx := t.Context()
	base := t.TempDir()
	primaryDir := filepath.Join(base, "primary-repo")
	worktreeDir := filepath.Join(base, "wt-branch")
	testutil.FailErr(t, "mkdir primary", os.MkdirAll(primaryDir, 0o755))
	testutil.FailErr(t, "seed primary file", os.WriteFile(filepath.Join(primaryDir, "app.txt"), []byte("primary-base\n"), 0o644))
	gittest.InitCommit(t, primaryDir, "initial commit")
	gittest.Run(t, primaryDir, "worktree", "add", "-b", "wt-branch", worktreeDir)
	adminDir := filepath.Join(primaryDir, ".git", "worktrees", "wt-branch")

	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, "root-wt", worktreeDir)
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	dataDir := testbaseline.DataDir(t, database)

	selector := platform.NewSelector(platform.Config{})
	selector.BudgetFor = func(class adapter.BudgetClass) adapter.BudgetFact {
		return adapter.BudgetFact{Class: class, Limit: 1 << 20, EntryCost: 1}
	}
	selector.Confinement = nil
	manager := workspace.NewManager(filepath.Join(dataDir, "worker-branches"), selector, workspace.Filesystem{})

	queueServices := NewSQLServices(database, 4)
	queue := queueServices.Queue
	queue.Branches.SetBaselineStore(sourceledger.New(database, filepath.Join(dataDir, "source-content"), sourceledger.Timing{}).Baselines)
	queue.Branches.SetWorkerWorkspaceManager(manager)

	jobID, err := queue.Enqueue(ctx, api.WorkerTask{ParentSessionID: "parent",
		ProjectID:       testdbseed.DefaultProjectID,
		WorkspacePath:   worktreeDir,
		WorkspaceRootID: "root-wt",
		Scope:           &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}},
		AgentType:       "implementer",
		Prompt:          "edit in linked worktree",
		Brief:           "edit in linked worktree",
	})
	testutil.FailErr(t, "enqueue", err)

	next, err := queue.ClaimNext(ctx, ClaimRequest{
		ProjectID:       testdbseed.DefaultProjectID,
		ClaimedBy:       "test",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "claim next", err)
	task, err := queue.Branches.ClaimWorkerBranch(ctx, jobID)
	testutil.FailErr(t, "claim branch", err)
	task.ClaimToken = next.ClaimToken

	if editWorker {
		testutil.FailErr(t, "worker edit app.txt", os.WriteFile(filepath.Join(task.WorkspaceRoot, "app.txt"), []byte("worker-edit\n"), 0o644))
		testutil.FailErr(t, "worker add file", os.WriteFile(filepath.Join(task.WorkspaceRoot, "worker_added.txt"), []byte("added-by-worker\n"), 0o644))
		// Record a worker commit in the isolated private Git repo so checkpoint promotion
		// imports real worker Git refs and objects into the linked worktree's shared repository.
		gittest.Run(t, task.WorkspaceRoot, "add", "app.txt", "worker_added.txt")
		gittest.Run(t, task.WorkspaceRoot, "commit", "--author=Worker Author <worker@example.com>", "-m", "worker linked worktree commit")
	} else {
		testutil.FailErr(t, "worker edit app.txt", os.WriteFile(filepath.Join(task.WorkspaceRoot, "app.txt"), []byte("converged-edit\n"), 0o644))
		gittest.Run(t, task.WorkspaceRoot, "add", "app.txt")
		gittest.Run(t, task.WorkspaceRoot, "commit", "--author=Worker Author <worker@example.com>", "-m", "worker converged commit")
	}

	if won, err := queue.Complete(ctx, task, api.WorkerResult{Status: "complete"}); err != nil || !won {
		t.Fatalf("Complete: won=%v err=%v", won, err)
	}

	service := &MergeService{
		Queue:    queue.reads,
		Branches: queue.Branches,
		Store:    queueServices.Promotions,
		DataDir:  dataDir,
	}
	roots := service.taskRootRefs(ctx, task)
	return linkedWorktreePromoteFixture{
		primaryDir:  primaryDir,
		worktreeDir: worktreeDir,
		adminDir:    adminDir,
		service:     service,
		task:        task,
		jobID:       jobID,
		roots:       roots,
	}
}

func TestPromoteOverlayOnRegisteredLinkedWorktree(t *testing.T) {
	ctx := t.Context()
	f := setupLinkedWorktreePromoteFixture(t, true)

	// Workspace write authority must remain strictly the registered linked worktree root.
	promote := PromoteRootsForTask(f.task, f.roots)
	if len(promote.Roots) != 1 || filepath.Clean(promote.Roots[0].Path) != filepath.Clean(f.worktreeDir) {
		t.Fatalf("PromoteRoots expanded beyond registered worktree: %+v", promote.Roots)
	}

	result, err := f.service.PromoteOverlay(ctx, "parent", f.jobID, api.PromoteOverlayInput{})
	testutil.FailErr(t, "PromoteOverlay", err)
	if result.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("PromoteOverlay status = %q, want %q (result=%+v)", result.Status, api.WorkerMergeStatusMerged, result)
	}

	// Linked worktree checkout receives the worker's bytes.
	gotApp, err := os.ReadFile(filepath.Join(f.worktreeDir, "app.txt"))
	testutil.FailErr(t, "read worktree app.txt", err)
	if string(gotApp) != "worker-edit\n" {
		t.Fatalf("worktree app.txt = %q, want %q", string(gotApp), "worker-edit\n")
	}
	gotAdded, err := os.ReadFile(filepath.Join(f.worktreeDir, "worker_added.txt"))
	testutil.FailErr(t, "read worktree worker_added.txt", err)
	if string(gotAdded) != "added-by-worker\n" {
		t.Fatalf("worktree worker_added.txt = %q, want %q", string(gotAdded), "added-by-worker\n")
	}

	// Primary repo checkout tree must remain untouched.
	primaryApp, err := os.ReadFile(filepath.Join(f.primaryDir, "app.txt"))
	testutil.FailErr(t, "read primary app.txt", err)
	if string(primaryApp) != "primary-base\n" {
		t.Fatalf("primary app.txt modified = %q, want %q", string(primaryApp), "primary-base\n")
	}
	if _, err := os.Stat(filepath.Join(f.primaryDir, "worker_added.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("primary worker_added.txt unexpectedly exists: err=%v", err)
	}

	// Imported worker checkpoint Git refs must preserve worker authorship in the shared Git repo.
	refsOut := strings.TrimSpace(gittest.Run(t, f.worktreeDir, "for-each-ref", "--format=%(refname) %(objectname)", "refs/lycaon/workers/"))
	if refsOut == "" {
		t.Fatalf("expected imported refs under refs/lycaon/workers/, got none")
	}
	var wtBranchOID string
	for _, line := range strings.Split(refsOut, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && strings.HasSuffix(fields[0], "/heads/wt-branch") {
			wtBranchOID = fields[1]
			break
		}
	}
	if wtBranchOID == "" {
		t.Fatalf("expected imported wt-branch ref under refs/lycaon/workers/, got:\n%s", refsOut)
	}
	authorOut := strings.TrimSpace(gittest.Run(t, f.worktreeDir, "log", "-1", "--format=%an <%ae> %s", wtBranchOID))
	if authorOut != "Worker Author <worker@example.com> worker linked worktree commit" {
		t.Fatalf("imported commit authorship = %q, want worker commit authorship", authorOut)
	}
}

func TestPromoteOverlayEmptyOnRegisteredLinkedWorktree(t *testing.T) {
	ctx := t.Context()
	f := setupLinkedWorktreePromoteFixture(t, false)
	// Converge the linked worktree to the exact worker bytes so PromoteOverlay takes the
	// finalizeEmptyPromote path while still importing checkpoint Git refs.
	testutil.FailErr(t, "converge worktree app.txt", os.WriteFile(filepath.Join(f.worktreeDir, "app.txt"), []byte("converged-edit\n"), 0o644))

	result, err := f.service.PromoteOverlay(ctx, "parent", f.jobID, api.PromoteOverlayInput{})
	testutil.FailErr(t, "PromoteOverlay empty", err)
	if result.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("empty PromoteOverlay status = %q, want %q (result=%+v)", result.Status, api.WorkerMergeStatusMerged, result)
	}

	primaryApp, err := os.ReadFile(filepath.Join(f.primaryDir, "app.txt"))
	testutil.FailErr(t, "read primary app.txt", err)
	if string(primaryApp) != "primary-base\n" {
		t.Fatalf("primary app.txt = %q, want %q", string(primaryApp), "primary-base\n")
	}
}

func TestPromoteOverlayRefusesInvalidOrTamperedGitMetadata(t *testing.T) {
	cases := []struct {
		name   string
		tamper func(t *testing.T, f linkedWorktreePromoteFixture)
	}{
		{
			name: "unknown external gitdir",
			tamper: func(t *testing.T, f linkedWorktreePromoteFixture) {
				external := filepath.Join(t.TempDir(), "external-repo")
				testutil.FailErr(t, "mkdir external", os.MkdirAll(external, 0o755))
				gittest.Init(t, external)
				testutil.FailErr(t, "rewrite .git to external", os.WriteFile(
					filepath.Join(f.worktreeDir, ".git"),
					[]byte("gitdir: "+filepath.Join(external, ".git")+"\n"),
					0o644,
				))
			},
		},
		{
			name: "symlinked .git",
			tamper: func(t *testing.T, f linkedWorktreePromoteFixture) {
				dotGit := filepath.Join(f.worktreeDir, ".git")
				testutil.FailErr(t, "remove .git", os.Remove(dotGit))
				testutil.FailErr(t, "symlink .git", os.Symlink(f.adminDir, dotGit))
			},
		},
		{
			name: "changed back-reference in worktree gitdir",
			tamper: func(t *testing.T, f linkedWorktreePromoteFixture) {
				otherDotGit := filepath.Join(t.TempDir(), "other-wt", ".git")
				testutil.FailErr(t, "tamper gitdir back-ref", os.WriteFile(
					filepath.Join(f.adminDir, "gitdir"),
					[]byte(otherDotGit+"\n"),
					0o644,
				))
			},
		},
		{
			name: "detached commondir removed",
			tamper: func(t *testing.T, f linkedWorktreePromoteFixture) {
				testutil.FailErr(t, "remove commondir", os.Remove(filepath.Join(f.adminDir, "commondir")))
			},
		},
		{
			name: "tampered foreign commondir",
			tamper: func(t *testing.T, f linkedWorktreePromoteFixture) {
				foreign := filepath.Join(t.TempDir(), "foreign-repo")
				testutil.FailErr(t, "mkdir foreign", os.MkdirAll(foreign, 0o755))
				gittest.Init(t, foreign)
				testutil.FailErr(t, "tamper commondir", os.WriteFile(
					filepath.Join(f.adminDir, "commondir"),
					[]byte(filepath.Join(foreign, ".git")+"\n"),
					0o644,
				))
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := setupLinkedWorktreePromoteFixture(t, true)
			tc.tamper(t, f)

			if got := authorizedPromoteGitDirs(f.task, f.roots); len(got) != 0 {
				t.Fatalf("authorizedPromoteGitDirs = %v, want empty for tampered metadata", got)
			}

			_, err := f.service.PromoteOverlay(ctx, "parent", f.jobID, api.PromoteOverlayInput{})
			if !errors.Is(err, checkpoint.ErrUnauthorizedGitDir) {
				t.Fatalf("PromoteOverlay err = %v, want ErrUnauthorizedGitDir", err)
			}

			// Failed promotion must roll back cleanly: neither linked worktree nor primary tree changed.
			gotWT, rErr := os.ReadFile(filepath.Join(f.worktreeDir, "app.txt"))
			testutil.FailErr(t, "read worktree app.txt", rErr)
			if string(gotWT) != "primary-base\n" {
				t.Fatalf("worktree app.txt after refusal = %q, want rollback to %q", string(gotWT), "primary-base\n")
			}
			gotPrimary, rErr := os.ReadFile(filepath.Join(f.primaryDir, "app.txt"))
			testutil.FailErr(t, "read primary app.txt", rErr)
			if string(gotPrimary) != "primary-base\n" {
				t.Fatalf("primary app.txt after refusal = %q, want %q", string(gotPrimary), "primary-base\n")
			}
		})
	}
}

func TestRecoverPromoteTransactionOnRegisteredLinkedWorktree(t *testing.T) {
	ctx := t.Context()
	f := setupLinkedWorktreePromoteFixture(t, true)

	// Simulate an interrupted promotion using the actual journal path: apply checkpoint
	// (files + Git refs) and leave the transaction uncommitted on disk.
	promote := PromoteRootsForTask(f.task, f.roots)
	dataDir := promoteTestDir(t, f.service, f.task)
	tx, err := beginPromoteTransactionWith(dataDir, f.jobID, nil, checkpoint.TransactionConfig{
		AuthorizedRootGitDirs: authorizedPromoteGitDirs(f.task, f.roots),
	})
	testutil.FailErr(t, "beginPromoteTransactionWith", err)
	bound, ok, err := f.service.buildBoundCheckpointPlan(ctx, ChatResults{}, f.task, f.roots, "", nil)
	testutil.FailErr(t, "buildBoundCheckpointPlan", err)
	if !ok {
		t.Fatal("expected checkpoint plan")
	}
	testutil.FailErr(t, "applyTaskCheckpoint", applyTaskCheckpoint(ctx, tx, f.task, f.roots, bound))

	// Confirm the uncommitted apply landed files and imported refs before recovery.
	gotApp, err := os.ReadFile(filepath.Join(f.worktreeDir, "app.txt"))
	testutil.FailErr(t, "read applied app.txt", err)
	if string(gotApp) != "worker-edit\n" {
		t.Fatalf("applied app.txt = %q, want %q", string(gotApp), "worker-edit\n")
	}
	if refs := strings.TrimSpace(gittest.Run(t, f.worktreeDir, "for-each-ref", "refs/lycaon/workers/")); refs == "" {
		t.Fatalf("expected imported refs before recovery")
	}

	// Recover via the actual journal path with the same registered root identity.
	found, err := recoverPromoteTransaction(ctx, dataDir, f.jobID, promote, f.task)
	testutil.FailErr(t, "recoverPromoteTransaction", err)
	if !found {
		t.Fatalf("recoverPromoteTransaction found = false, want true")
	}

	// Linked worktree files and imported Git refs must be rolled back; primary repo stays untouched.
	restoredApp, err := os.ReadFile(filepath.Join(f.worktreeDir, "app.txt"))
	testutil.FailErr(t, "read restored app.txt", err)
	if string(restoredApp) != "primary-base\n" {
		t.Fatalf("restored app.txt = %q, want %q", string(restoredApp), "primary-base\n")
	}
	if _, err := os.Stat(filepath.Join(f.worktreeDir, "worker_added.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worker_added.txt still exists after recovery: err=%v", err)
	}
	if refs := strings.TrimSpace(gittest.Run(t, f.worktreeDir, "for-each-ref", "refs/lycaon/")); refs != "" {
		t.Fatalf("expected refs/lycaon/ rolled back after recovery, got:\n%s", refs)
	}
	primaryApp, err := os.ReadFile(filepath.Join(f.primaryDir, "app.txt"))
	testutil.FailErr(t, "read primary app.txt", err)
	if string(primaryApp) != "primary-base\n" {
		t.Fatalf("primary app.txt = %q, want %q", string(primaryApp), "primary-base\n")
	}
}

func TestRecoverPromoteTransactionRefusesChangedGitMetadataAcrossRestart(t *testing.T) {
	ctx := t.Context()
	f := setupLinkedWorktreePromoteFixture(t, true)

	// Apply checkpoint into the actual journal and leave it uncommitted (simulating crash before commit).
	promote := PromoteRootsForTask(f.task, f.roots)
	dataDir := promoteTestDir(t, f.service, f.task)
	tx, err := beginPromoteTransactionWith(dataDir, f.jobID, nil, checkpoint.TransactionConfig{
		AuthorizedRootGitDirs: authorizedPromoteGitDirs(f.task, f.roots),
	})
	testutil.FailErr(t, "beginPromoteTransactionWith", err)
	bound, ok, err := f.service.buildBoundCheckpointPlan(ctx, ChatResults{}, f.task, f.roots, "", nil)
	testutil.FailErr(t, "buildBoundCheckpointPlan", err)
	if !ok {
		t.Fatal("expected checkpoint plan")
	}
	testutil.FailErr(t, "applyTaskCheckpoint", applyTaskCheckpoint(ctx, tx, f.task, f.roots, bound))

	// Before restart/recovery, swap worktreeDir/.git to a DIFFERENT structurally valid
	// linked worktree admin dir pointing back to worktreeDir/.git.
	otherBase := t.TempDir()
	otherRepo := filepath.Join(otherBase, "other-repo")
	testutil.FailErr(t, "mkdir other-repo", os.MkdirAll(otherRepo, 0o755))
	testutil.FailErr(t, "seed other-repo", os.WriteFile(filepath.Join(otherRepo, "other.txt"), []byte("other\n"), 0o644))
	gittest.InitCommit(t, otherRepo, "other init")
	otherAdmin := filepath.Join(otherRepo, ".git", "worktrees", "wt-branch")
	testutil.FailErr(t, "mkdir other admin", os.MkdirAll(otherAdmin, 0o755))
	dotGit := filepath.Join(f.worktreeDir, ".git")
	testutil.FailErr(t, "write other back-ref", os.WriteFile(filepath.Join(otherAdmin, "gitdir"), []byte(dotGit+"\n"), 0o644))
	testutil.FailErr(t, "write other commondir", os.WriteFile(filepath.Join(otherAdmin, "commondir"), []byte("../..\n"), 0o644))
	testutil.FailErr(t, "swap worktree .git to otherRepo", os.WriteFile(dotGit, []byte("gitdir: "+otherAdmin+"\n"), 0o644))

	// Recovery must refuse with typed ErrUnauthorizedGitDir because the durable journal
	// recorded the original gitdir/commondir identity, not otherRepo.
	found, err := recoverPromoteTransaction(ctx, dataDir, f.jobID, promote, f.task)
	if !found {
		t.Fatalf("recoverPromoteTransaction found = false, want true")
	}
	if !errors.Is(err, checkpoint.ErrUnauthorizedGitDir) {
		t.Fatalf("recoverPromoteTransaction err = %v, want ErrUnauthorizedGitDir", err)
	}
	if refs := strings.TrimSpace(gittest.Run(t, otherRepo, "for-each-ref", "refs/lycaon/")); refs != "" {
		t.Fatalf("foreign repo unexpectedly mutated during refused recovery: %s", refs)
	}
}

func TestAuthorizedPromoteGitDirsIsRootScoped(t *testing.T) {
	base := t.TempDir()
	primaryDir := filepath.Join(base, "primary-repo")
	wtA := filepath.Join(base, "wt-a")
	rootB := filepath.Join(base, "root-b")
	testutil.FailErr(t, "mkdir primary", os.MkdirAll(primaryDir, 0o755))
	testutil.FailErr(t, "seed primary", os.WriteFile(filepath.Join(primaryDir, "a.txt"), []byte("a\n"), 0o644))
	gittest.InitCommit(t, primaryDir, "init")
	gittest.Run(t, primaryDir, "worktree", "add", "-b", "branch-a", wtA)
	adminA := filepath.Join(primaryDir, ".git", "worktrees", "wt-a")

	// Root B borrows Root A's administrative directory (cross-root impostor).
	testutil.FailErr(t, "mkdir rootB", os.MkdirAll(rootB, 0o755))
	testutil.FailErr(t, "write impostor .git", os.WriteFile(filepath.Join(rootB, ".git"), []byte("gitdir: "+adminA+"\n"), 0o644))

	roots := []projectroot.RootRef{
		{ID: "root-a", Path: wtA, IsPrimary: true},
		{ID: "root-b", Path: rootB},
	}
	auth := authorizedPromoteGitDirs(nil, roots)
	if _, ok := auth["root-a"]; !ok {
		t.Fatalf("expected root-a to be authorized, got %+v", auth)
	}
	if _, ok := auth["root-b"]; ok {
		t.Fatalf("expected cross-root impostor root-b to be excluded, got %+v", auth)
	}
}

// completedWorkerResult runs a worker that changes its own copy of source, and returns the service
// that lands the result.
func completedWorkerResult(t *testing.T, source string, work func(branch string), attached ...projectroot.RootRef) (*MergeService, string, db.Handle) {
	t.Helper()
	ctx := t.Context()
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, "root", source)
	for _, root := range attached {
		testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, root.ID, root.Path)
	}
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	dataDir := testbaseline.DataDir(t, database)
	selector := platform.NewSelector(platform.Config{})
	selector.BudgetFor = func(class adapter.BudgetClass) adapter.BudgetFact {
		return adapter.BudgetFact{Class: class, Limit: 1 << 20, EntryCost: 1}
	}
	selector.Confinement = nil
	services := NewSQLServices(database, 4)
	queue := services.Queue
	projects := project.NewSQLRegistry(database)
	queue.Branches.SetProjectStore(projects)
	ledger := sourceledger.New(database, filepath.Join(dataDir, "source-content"), sourceledger.Timing{})
	queue.Branches.SetBaselineStore(ledger.Baselines)
	queue.Branches.SetWorkerWorkspaceManager(workspace.NewManager(filepath.Join(dataDir, "worker-branches"), selector, workspace.Filesystem{}))
	jobRoots := []api.WorkerJobRoot{{ID: "root", Label: "root", Path: source, IsPrimary: true}}
	for _, root := range attached {
		jobRoots = append(jobRoots, api.WorkerJobRoot{ID: root.ID, Label: root.ID, Path: root.Path})
	}
	id, err := queue.Enqueue(ctx, api.WorkerTask{ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: source, WorkspaceRootID: "root",
		WorkspaceRoots: jobRoots,
		Scope:          &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}},
		AgentType:      "implementer", Prompt: "edit", Brief: "edit",
	})
	testutil.FailErr(t, "enqueue", err)
	next, err := queue.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim next", err)
	task, err := queue.Branches.ClaimWorkerBranch(ctx, id)
	testutil.FailErr(t, "claim branch", err)
	task.ClaimToken = next.ClaimToken
	work(task.WorkspaceRoot)
	if won, err := queue.Complete(ctx, task, api.WorkerResult{Status: "complete"}); err != nil || !won {
		t.Fatalf("complete: won=%v err=%v", won, err)
	}
	return &MergeService{
		Queue: queue.reads, Branches: queue.Branches, Store: services.Promotions, DataDir: dataDir,
		SourceLedger: ledger, SourceHistory: ledger.Walk, Projects: projects,
	}, id, database
}

func TestWorkerPromoteRoundTripsSelfIdentifyingEncodings(t *testing.T) {
	for _, encoding := range testutil.SelfIdentifyingTextEncodings() {
		t.Run(encoding, func(t *testing.T) {
			source := t.TempDir()
			before := testutil.EncodeTextFixture(t, "before 世界\n", encoding)
			after := testutil.EncodeTextFixture(t, "after 世界\n", encoding)
			testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(source, "notes.txt"), before, 0o600))
			service, id, _ := completedWorkerResult(t, source, func(branch string) {
				testutil.FailErr(t, "worker edit", os.WriteFile(filepath.Join(branch, "notes.txt"), after, 0o600))
			})

			result, err := service.PromoteOverlay(t.Context(), "parent", id, api.PromoteOverlayInput{})
			testutil.FailErr(t, "promote", err)
			if result.Status != api.WorkerMergeStatusMerged {
				t.Fatalf("promotion = %+v", result)
			}
			got, err := os.ReadFile(filepath.Join(source, "notes.txt"))
			testutil.FailErr(t, "read promoted bytes", err)
			if !bytes.Equal(got, after) {
				t.Fatalf("promoted bytes=%x want=%x", got, after)
			}
		})
	}
}

// The project replaces a folder with a link to another while a worker edits a file in both. Neither
// the automatic resolutions nor two explicit ones may land both edits: one is chosen, or nothing
// is written.
func TestPromoteChoosesOneOfTwoPathsToOneFile(t *testing.T) {
	ctx := t.Context()
	source := t.TempDir()
	for _, folder := range []string{"new", "old"} {
		testutil.FailErr(t, "create folder", os.Mkdir(filepath.Join(source, folder), 0o755))
		testutil.FailErr(t, "seed "+folder, os.WriteFile(filepath.Join(source, folder, "a.txt"), []byte("base\n"), 0o644))
	}
	service, id, _ := completedWorkerResult(t, source, func(branch string) {
		for _, folder := range []string{"new", "old"} {
			testutil.FailErr(t, "worker edits "+folder, os.WriteFile(filepath.Join(branch, folder, "a.txt"), []byte(folder+" edit\n"), 0o644))
		}
	})
	testutil.FailErr(t, "remove folder", os.RemoveAll(filepath.Join(source, "old")))
	testutil.FailErr(t, "link folder", os.Symlink("new", filepath.Join(source, "old")))

	preview, err := service.PreviewForSession(ctx, "parent", id, "full", nil)
	testutil.FailErr(t, "preview", err)
	if len(preview.Conflicts) != 2 || len(preview.CleanPaths) != 0 {
		t.Fatalf("preview conflicts = %+v, clean = %v", preview.Conflicts, preview.CleanPaths)
	}
	for _, conflict := range preview.Conflicts {
		if conflict.Reason != api.WorkerPromoteReasonSharedTarget {
			t.Fatalf("conflict = %+v", conflict)
		}
	}
	theirs := func(path string) api.WorkerPromoteResolution {
		return api.WorkerPromoteResolution{Path: path, Action: api.WorkerPromoteResolutionActionKeepTheirs}
	}
	for name, resolutions := range map[string][]api.WorkerPromoteResolution{
		"no resolution": nil,
		"both paths":    {theirs("new/a.txt"), theirs("old/a.txt")},
	} {
		_, err := service.PromoteOverlay(ctx, "parent", id, api.PromoteOverlayInput{Resolutions: resolutions})
		var reject *toolrejection.ToolReject
		if !errors.As(err, &reject) || reject.Code != policycode.OverlayPromoteConflict {
			t.Fatalf("%s: promote = %v", name, err)
		}
		if body, err := os.ReadFile(filepath.Join(source, "new", "a.txt")); err != nil || string(body) != "base\n" {
			t.Fatalf("%s: refused promotion left %q, %v", name, body, err)
		}
	}
	result, err := service.PromoteOverlay(ctx, "parent", id, api.PromoteOverlayInput{Resolutions: []api.WorkerPromoteResolution{
		theirs("old/a.txt"), {Path: "new/a.txt", Action: api.WorkerPromoteResolutionActionDrop},
	}})
	testutil.FailErr(t, "promote one path", err)
	if result.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("promotion = %+v", result)
	}
	if body, err := os.ReadFile(filepath.Join(source, "new", "a.txt")); err != nil || string(body) != "old edit\n" {
		t.Fatalf("landed %q, %v", body, err)
	}
}

// A choice for a file in a folder that replaces a link lands in that folder. The file that the link
// led to was not touched by the worker and stays the project's.
func TestPromoteChoiceLandsInAReplacedLinkedFolder(t *testing.T) {
	for name, resolution := range map[string]api.WorkerPromoteResolution{
		"keep theirs":    {Path: "linked/a.txt", Action: api.WorkerPromoteResolutionActionKeepTheirs},
		"merged content": {Path: "linked/a.txt", Action: api.WorkerPromoteResolutionActionKeepBoth, Content: "worker\n"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			source := t.TempDir()
			testutil.FailErr(t, "create folder", os.Mkdir(filepath.Join(source, "real"), 0o755))
			testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(source, "real", "a.txt"), []byte("project\n"), 0o644))
			testutil.FailErr(t, "link folder", os.Symlink("real", filepath.Join(source, "linked")))
			before, err := os.Stat(filepath.Join(source, "real", "a.txt"))
			testutil.FailErr(t, "stat before", err)
			service, id, _ := completedWorkerResult(t, source, func(branch string) {
				testutil.FailErr(t, "worker removes link", os.Remove(filepath.Join(branch, "linked")))
				testutil.FailErr(t, "worker creates folder", os.Mkdir(filepath.Join(branch, "linked"), 0o755))
				testutil.FailErr(t, "worker writes", os.WriteFile(filepath.Join(branch, "linked", "a.txt"), []byte("worker\n"), 0o644))
			})
			result, err := service.PromoteOverlay(ctx, "parent", id, api.PromoteOverlayInput{Resolutions: []api.WorkerPromoteResolution{resolution}})
			testutil.FailErr(t, "promote", err)
			if result.Status != api.WorkerMergeStatusMerged {
				t.Fatalf("promotion = %+v", result)
			}
			for rel, want := range map[string]string{"real/a.txt": "project\n", "linked/a.txt": "worker\n"} {
				if body, err := os.ReadFile(filepath.Join(source, rel)); err != nil || string(body) != want {
					t.Errorf("%s = %q, %v, want %q", rel, body, err, want)
				}
			}
			after, err := os.Stat(filepath.Join(source, "real", "a.txt"))
			testutil.FailErr(t, "stat after", err)
			if !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
				t.Error("the landing wrote a file the worker did not touch")
			}
			if info, err := os.Lstat(filepath.Join(source, "linked")); err != nil || !info.IsDir() {
				t.Errorf("linked = %v, %v, want a folder", info, err)
			}
		})
	}
}

// Either of an edit and a deletion that meet in one place can be the one that lands.
func TestPromoteLandsTheChosenOfAnEditAndADeletion(t *testing.T) {
	for kept, want := range map[string]string{"new/a.txt": "new edit\n", "old/a.txt": ""} {
		t.Run(kept, func(t *testing.T) {
			source := t.TempDir()
			for _, folder := range []string{"new", "old"} {
				testutil.FailErr(t, "create folder", os.Mkdir(filepath.Join(source, folder), 0o755))
				testutil.FailErr(t, "seed "+folder, os.WriteFile(filepath.Join(source, folder, "a.txt"), []byte("base\n"), 0o644))
			}
			service, id, _ := completedWorkerResult(t, source, func(branch string) {
				testutil.FailErr(t, "worker edits", os.WriteFile(filepath.Join(branch, "new", "a.txt"), []byte("new edit\n"), 0o644))
				testutil.FailErr(t, "worker deletes", os.Remove(filepath.Join(branch, "old", "a.txt")))
			})
			testutil.FailErr(t, "remove folder", os.RemoveAll(filepath.Join(source, "old")))
			testutil.FailErr(t, "link folder", os.Symlink("new", filepath.Join(source, "old")))
			dropped := map[string]string{"new/a.txt": "old/a.txt", "old/a.txt": "new/a.txt"}[kept]
			result, err := service.PromoteOverlay(t.Context(), "parent", id, api.PromoteOverlayInput{Resolutions: []api.WorkerPromoteResolution{
				{Path: kept, Action: api.WorkerPromoteResolutionActionKeepTheirs}, {Path: dropped, Action: api.WorkerPromoteResolutionActionDrop},
			}})
			testutil.FailErr(t, "promote", err)
			if result.Status != api.WorkerMergeStatusMerged {
				t.Fatalf("promotion = %+v", result)
			}
			body, err := os.ReadFile(filepath.Join(source, "new", "a.txt"))
			if want == "" && !errors.Is(err, os.ErrNotExist) || want != "" && (err != nil || string(body) != want) {
				t.Fatalf("landed %q, %v, want %q", body, err, want)
			}
		})
	}
}

func TestPromoteKeepsTheSelectedNames(t *testing.T) {
	for _, mode := range []string{"primary", "other"} {
		t.Run(mode, func(t *testing.T) {
			primary := t.TempDir()
			source, subdir, prefix := primary, "", ""
			var extra []projectroot.RootRef
			if mode == "other" {
				source = t.TempDir()
				extra = append(extra, projectroot.RootRef{ID: "other", Path: source})
				dir, err := projectroot.BranchDirForID("other")
				testutil.FailErr(t, "secondary folder", err)
				subdir, prefix = dir, "@other/"
			}
			names := []string{"z", " z", "z ", " "}
			rng := rand.New(rand.NewPCG(41, 57))
			for range 4 {
				name := fmt.Sprintf("%x", rng.Uint32())
				if runtime.GOOS != "windows" {
					name += `\x`
				}
				names = append(names, " "+name, name+" ")
			}
			write := func(root, who string) {
				t.Helper()
				for _, name := range names {
					testutil.FailErr(t, "write sibling", os.WriteFile(filepath.Join(root, name), []byte(who+name+"\n"), 0o644))
				}
			}
			write(source, "base")
			service, id, database := completedWorkerResult(t, primary, func(branch string) {
				write(filepath.Join(branch, subdir), "worker")
			}, extra...)
			write(source, "project")
			preview, err := service.PreviewForSession(t.Context(), "parent", id, "full", nil)
			testutil.FailErr(t, "preview neighbors", err)
			seen := map[string]bool{}
			for _, conflict := range preview.Conflicts {
				if seen[conflict.Path] {
					t.Fatalf("repeated conflict for %q", conflict.Path)
				}
				seen[conflict.Path] = true
			}
			rootID := "root"
			if len(extra) > 0 {
				rootID = extra[0].ID
			}
			want := map[sourcefeed.Address]string{}
			var choices []any
			for i, name := range names {
				if !seen[prefix+name] {
					t.Fatalf("missing conflict for %q in %v", prefix+name, seen)
				}
				action := api.WorkerPromoteResolutionActionKeepTheirs
				if i > 0 && i%2 == 0 {
					action = api.WorkerPromoteResolutionActionKeepOurs
				} else {
					want[sourcefeed.Address{RootID: rootID, Path: name}] = "worker" + name + "\n"
				}
				choices = append(choices, map[string]any{"path": prefix + name, "action": string(action)})
			}
			checkEditor := openPromotedSiblings(t, database, service, rootID, id, want)
			roots := append([]projectroot.RootRef{{ID: "root", Path: primary, IsPrimary: true}}, extra...)
			events := landingEvents(t, roots)
			result, err := service.PromoteOverlay(t.Context(), "parent", id, api.PromoteOverlayInput{Resolutions: parsePromoteResolutions(choices)})
			testutil.FailErr(t, "promote neighbors", err)
			if result.Status != api.WorkerMergeStatusMerged {
				t.Fatalf("promotion = %+v", result)
			}
			for _, name := range names {
				body, ok := want[sourcefeed.Address{RootID: rootID, Path: name}]
				if !ok {
					body = "project" + name + "\n"
				}
				got, err := os.ReadFile(filepath.Join(source, name))
				if err != nil || string(got) != body {
					t.Fatalf("%q landed %q, %v, want %q", name, got, err, body)
				}
			}
			checkPromotedNames(t, db.New(database), rootID, events(), want)
			checkEditor()
		})
	}
}

func openPromotedSiblings(t *testing.T, database db.Handle, svc *MergeService, rootID, jobID string, want map[sourcefeed.Address]string) func() {
	t.Helper()
	ledger := svc.SourceLedger.(*sourceledger.Store)
	store := editordoctest.NewStore(database)
	mutations := projectsource.NewSourceMutationService(database, ledger)
	t.Cleanup(func() { testutil.FailErr(t, "close source mutations", mutations.Close()) })
	docs := editordoc.New(store, ledger, ledger.History, svc.Projects, documentcore.New)
	docs.SetSourceMutations(mutations)
	t.Cleanup(func() { testutil.FailErr(t, "close editor", docs.Close(context.Background())) })
	svc.Documents = docs
	project, err := svc.Projects.Get(t.Context(), testdbseed.DefaultProjectID)
	testutil.FailErr(t, "read project", err)
	open := map[string]string{}
	for _, name := range []string{"z", " z", " "} {
		doc, err := docs.Open(t.Context(), project, name, rootID, "", "window", nil)
		testutil.FailErr(t, "open sibling", err)
		if doc.Path != name || doc.Draft != "project"+name+"\n" {
			t.Fatalf("opened %q as %q with %q", name, doc.Path, doc.Draft)
		}
		open[name] = doc.ID
	}
	return func() {
		t.Helper()
		for name, id := range open {
			got, err := store.Get(t.Context(), id)
			testutil.FailErr(t, "reload held document", err)
			body := want[sourcefeed.Address{RootID: rootID, Path: name}]
			if got.Path != name || got.Draft != body || got.BaseContent != body || got.Dirty {
				t.Fatalf("open sibling %q became %q with %q, want %q", name, got.Path, got.Draft, body)
			}
			var author string
			testutil.FailErr(t, "read worker attribution", database.QueryRowContext(t.Context(),
				"SELECT job_id FROM source_text_contributions WHERE document_id=? AND revision=?", id, got.Revision).Scan(&author))
			if author != jobID {
				t.Fatalf("%q credited to %q, want %q", name, author, jobID)
			}
		}
	}
}

func landingEvents(t *testing.T, roots []projectroot.RootRef) func() []sourcefeed.Address {
	t.Helper()
	var changed []sourcefeed.Address
	workspaceID := sourceworkspace.ID(testdbseed.DefaultProjectID, roots)
	t.Cleanup(sourcefeed.Subscribe(testdbseed.DefaultProjectID, workspaceID, func(n sourcefeed.Notice) {
		changed = append(changed, n.Changed...)
	}))
	return func() []sourcefeed.Address { return changed }
}

func checkPromotedNames(t *testing.T, q *db.Queries, rootID string, changed []sourcefeed.Address, want map[sourcefeed.Address]string) {
	t.Helper()
	heads, err := q.ListSourceRootHeads(t.Context(), db.ListSourceRootHeadsParams{ProjectID: testdbseed.DefaultProjectID, RootID: rootID})
	testutil.FailErr(t, "read landed history", err)
	if len(changed) != len(want) || len(heads) != len(want) {
		t.Fatalf("got %v and %d history entries, want %v", changed, len(heads), want)
	}
	counts := map[sourcefeed.Address]int{}
	for _, addr := range changed {
		counts[addr]++
	}
	for _, head := range heads {
		addr := sourcefeed.Address{RootID: head.RootID, Path: head.Path}
		body, ok := want[addr]
		if !ok || counts[addr] != 1 || head.ContentSha256 != fmt.Sprintf("%x", sha256.Sum256([]byte(body))) {
			t.Fatalf("unexpected history for %q, digest %q, events %v", addr, head.ContentSha256, changed)
		}
		delete(counts, addr)
	}
}

type captureLandingRefs struct {
	held []editordoc.PathRef
}

func (c *captureLandingRefs) HoldPromotedDocuments(_ context.Context, _ *project.Project, refs []editordoc.PathRef) (editordoc.PromotedDocumentHold, error) {
	c.held = append(c.held, refs...)
	return nil, nil
}

func TestPromoteFolderNamedLikeRoot(t *testing.T) {
	for _, mode := range []string{"both", "literal", "drop"} {
		t.Run(mode, func(t *testing.T) {
			source := filepath.Join(t.TempDir(), "root")
			testutil.FailErr(t, "create directory", os.MkdirAll(filepath.Join(source, "@root"), 0o755))
			all := []string{"a", "@root/a"}
			write := func(dir, name, body string) {
				t.Helper()
				testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644))
			}
			for _, name := range all {
				write(source, name, "original "+name)
			}
			edit := all
			if mode == "literal" {
				edit = all[1:]
			}
			want := map[sourcefeed.Address]string{}
			service, id, database := completedWorkerResult(t, source, func(branch string) {
				for _, name := range edit {
					write(branch, name, "changed "+name)
					if mode != "drop" || name == "a" {
						want[sourcefeed.Address{RootID: "root", Path: name}] = "changed " + name
					}
				}
			})
			task, ok := service.Queue.Get(id)
			if !ok {
				t.Fatal("missing completed task")
			}
			roots := service.taskRootRefs(t.Context(), task)
			if len(roots) != 1 || roots[0].Label != "root" {
				t.Fatalf("unexpected roots %+v", roots)
			}
			doc := &captureLandingRefs{}
			service.Documents = doc
			events := landingEvents(t, roots)
			const displayed = "./@root/a"
			preview, err := service.PreviewForSession(t.Context(), "parent", id, "full", parseOverlayPathFilter(displayed))
			testutil.FailErr(t, "preview", err)
			if len(preview.Paths) != 1 || preview.Paths[0] != displayed || len(preview.CleanPaths) != 1 || preview.CleanPaths[0] != displayed {
				t.Errorf("selected paths %q, clean %q", preview.Paths, preview.CleanPaths)
			}
			var in api.PromoteOverlayInput
			if mode == "drop" {
				in.Resolutions = parsePromoteResolutions([]any{map[string]any{"path": displayed, "action": string(api.WorkerPromoteResolutionActionDrop)}})
			}
			result, err := service.PromoteOverlay(t.Context(), "parent", id, in)
			testutil.FailErr(t, "promote", err)
			if result.Status != api.WorkerMergeStatusMerged {
				t.Fatalf("promotion status %q", result.Status)
			}
			for _, name := range all {
				got, readErr := os.ReadFile(filepath.Join(source, name))
				body, modified := want[sourcefeed.Address{RootID: "root", Path: name}]
				if !modified {
					body = "original " + name
				}
				if readErr != nil || string(got) != body {
					t.Errorf("%q landed %q, err %v, expected %q", name, got, readErr, body)
				}
			}
			held := map[sourcefeed.Address]int{}
			for _, ref := range doc.held {
				held[sourcefeed.Address{RootID: ref.RootID, Path: ref.Path}]++
			}
			if len(held) != len(want) {
				t.Errorf("held %v, want %v", held, want)
			}
			for addr := range want {
				if held[addr] != 1 {
					t.Errorf("expected one hold for %v, got %v", addr, held)
				}
			}
			checkPromotedNames(t, db.New(database), "root", events(), want)
		})
	}
}

type redirectOnClaim struct {
	MergeStore
	redirect func()
}

func (s redirectOnClaim) BeginMergeApply(ctx context.Context, id string) (string, bool, error) {
	token, claimed, err := s.MergeStore.BeginMergeApply(ctx, id)
	if err == nil && claimed {
		s.redirect()
	}
	return token, claimed, err
}

func TestPromoteRechecksTheSelectedDestination(t *testing.T) {
	for _, action := range []api.WorkerPromoteResolutionAction{api.WorkerPromoteResolutionActionKeepTheirs, api.WorkerPromoteResolutionActionDrop} {
		for _, when := range []string{"claim", "finish"} {
			t.Run(string(action)+"/"+when, func(t *testing.T) {
				source := t.TempDir()
				for _, dir := range []string{"original", "other", "selected"} {
					testutil.FailErr(t, "make directory", os.Mkdir(filepath.Join(source, dir), 0755))
					testutil.FailErr(t, "seed entry", os.WriteFile(filepath.Join(source, dir, "file.txt"), []byte("same"), 0644))
				}
				svc, id, _ := completedWorkerResult(t, source, func(branch string) {
					testutil.FailErr(t, "worker edit", os.WriteFile(filepath.Join(branch, "selected/file.txt"), []byte("worker"), 0644))
					testutil.FailErr(t, "worker adds independent file", os.WriteFile(filepath.Join(branch, "another.txt"), []byte("worker"), 0644))
				})
				alias := filepath.Join(source, "selected")
				testutil.FailErr(t, "move folder", os.Rename(alias, alias+".old"))
				testutil.FailErr(t, "point to original", os.Symlink("original", alias))
				claimed := false
				redirect := func() {
					claimed = true
					testutil.FailErr(t, "remove alias", os.Remove(alias))
					testutil.FailErr(t, "change destination", os.Symlink("other", alias))
				}
				if when == "claim" {
					svc.Store = redirectOnClaim{MergeStore: svc.Store, redirect: redirect}
				} else {
					svc.beforeSettle = func(context.Context) { redirect() }
				}
				out, err := svc.PromoteOverlay(t.Context(), "parent", id, api.PromoteOverlayInput{Resolutions: []api.WorkerPromoteResolution{{Action: action, Path: "selected/file.txt"}}})
				if !claimed || !errors.Is(err, checkpoint.ErrStalePreviewTargetChanged) || out.Status == api.WorkerMergeStatusMerged {
					t.Fatalf("claim %v, status %s, error %v", claimed, out.Status, err)
				}
				for _, dir := range []string{"original", "other"} {
					if body, err := os.ReadFile(filepath.Join(source, dir, "file.txt")); err != nil || string(body) != "same" {
						t.Fatalf("%s got %q, error %v", dir, body, err)
					}
				}
				if _, err := os.Lstat(filepath.Join(source, "another.txt")); !os.IsNotExist(err) {
					t.Fatalf("independent entry %v", err)
				}
			})
		}
	}

}
func TestPromoteRequiresTheProjectToHoldARecordedLanding(t *testing.T) {
	source := t.TempDir()
	svc, id, _ := completedWorkerResult(t, source, func(branch string) {
		testutil.FailErr(t, "worker adds file", os.WriteFile(filepath.Join(branch, "file"), []byte("worker"), 0644))
	})
	task, ok := svc.Queue.Get(id)
	if !ok {
		t.Fatal("missing job")
	}
	roots, err := workspace.LoadBranchRoots(task.WorkspaceRoot)
	testutil.FailErr(t, "find roots", err)
	cp, err := promotionCheckpointID(t.Context(), task, nil)
	testutil.FailErr(t, "select checkpoint", err)
	_, bound, err := svc.inspectPromotePlan(t.Context(), ChatResults{}, task, roots, cp)
	testutil.FailErr(t, "bind landing", err)
	tx, err := checkpoint.BeginTransaction(checkpoint.TransactionConfig{Dir: filepath.Join(t.TempDir(), "prior"), ID: "prior"})
	testutil.FailErr(t, "begin", err)
	_, applyErr := session.ApplyTaskCheckpoint(t.Context(), tx, task, roots, bound.preview)
	testutil.FailErr(t, "land prior checkpoint", applyErr)
	testutil.FailErr(t, "commit prior landing", tx.Commit())
	file := filepath.Join(source, "file")
	testutil.FailErr(t, "remove landed file", os.Remove(file))
	out, err := svc.PromoteOverlay(t.Context(), "parent", id, api.PromoteOverlayInput{})
	if err == nil || out.Status == api.WorkerMergeStatusMerged {
		t.Fatalf("claimed a missing landing: status %s, error %v", out.Status, err)
	}
	if _, err := os.Lstat(file); !os.IsNotExist(err) {
		t.Fatalf("removed file changed: %v", err)
	}
}
