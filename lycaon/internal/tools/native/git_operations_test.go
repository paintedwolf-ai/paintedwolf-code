package native

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/tools"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

func TestGitCheckoutReviewsInstructionFilesBeforeChangingBranch(t *testing.T) {
	dir := t.TempDir()
	gittest.Init(t, dir)
	gittest.Run(t, dir, "config", "user.name", "Test")
	gittest.Run(t, dir, "config", "user.email", "test@example.com")
	// The host treats case variants as instruction files on every platform.
	path := filepath.Join(dir, "content", "sdk", "agents.md")
	testutil.FailErr(t, "create docs directory", os.MkdirAll(filepath.Dir(path), 0o755))
	testutil.FailErr(t, "write initial policy", os.WriteFile(path, []byte("first\n"), 0o644))
	gittest.Run(t, dir, "add", "--", "content/sdk/agents.md")
	gittest.Run(t, dir, "commit", "-m", "Initial")
	gittest.Run(t, dir, "branch", "-M", "main")
	gittest.Run(t, dir, "checkout", "-b", "feature")
	testutil.FailErr(t, "change policy", os.WriteFile(path, []byte("second\n"), 0o644))
	gittest.Run(t, dir, "add", "--", "content/sdk/agents.md")
	gittest.Run(t, dir, "commit", "-m", "Feature")
	mutations := GitMutations{Git: git.NewManagerAt(t.TempDir()), Boundary: nativefixture.Boundary(t)}
	checkout := git.OperationRequest{Kind: "checkout", Branch: "main"}
	tc := nativefixture.Context(dir)
	refused := errors.New("review declined")
	reviewed := false
	tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
		reviewed = true
		if len(changes) != 2 || changes[0].Path != path || changes[0].Preview.Before != "second\n" || changes[0].Preview.After != "first\n" {
			t.Fatalf("wrong instruction preview: %+v", changes)
		}
		return refused
	}
	_, err := mutations.Operate(t.Context(), tc, checkout)
	if !reviewed || !errors.Is(err, refused) {
		t.Fatalf("approval did not protect checkout: %v reviewed=%v", err, reviewed)
	}
	if branch := gittest.Run(t, dir, "branch", "--show-current"); branch != "feature\n" {
		t.Fatalf("branch changed before approval: %q", branch)
	}
	tc.Files.FileChangeReview = func(context.Context, []tools.FileChange) error { return nil }
	_, err = mutations.Operate(t.Context(), tc, checkout)
	testutil.FailErr(t, "approved checkout", err)
	if branch := gittest.Run(t, dir, "branch", "--show-current"); branch != "main\n" {
		t.Fatalf("checkout did not finish: %q", branch)
	}
}

type partialOperationGit struct{ git.GitManager }

func (partialOperationGit) Operate(context.Context, string, git.OperationRequest) (git.OperationResult, error) {
	return git.OperationResult{Status: "conflicts", Attempted: true, AfterObserved: true, After: git.RepositoryState{MergeHead: "retained-merge", Conflicts: []string{"file.txt"}}, Paths: []string{"file.txt"}}, nil
}

func TestGitMutationAdmitsRootBeforePathlessOrDotOperations(t *testing.T) {
	for _, paths := range [][]string{nil, {"."}} {
		tc := nativefixture.Context(t.TempDir())
		tc.Source.Roots = nil
		_, err := (GitMutations{Git: partialOperationGit{}, Boundary: nativefixture.Boundary(t)}).Operate(t.Context(), tc, git.OperationRequest{Kind: "merge", Paths: paths})
		if rejection := toolrejection.AsToolReject(err); rejection == nil || rejection.Code != policycode.ProjectHasNoRoots {
			t.Fatalf("paths %v root admission = %v", paths, err)
		}
	}
}

func TestGitOperationsOnWorkerWriteLegsAcrossAdapters(t *testing.T) {
	for _, adapter := range []string{"mounted-double", "eagercopy"} {
		t.Run(adapter, func(t *testing.T) {
			verifyWorkerWriteLegGitTools(t, adapter)
		})
	}
}

func setupAdapterWorkerView(t *testing.T, trunkDir, adapter string) (*privategit.Manager, string, string) {
	t.Helper()
	mgr, err := privategit.NewManager(privategit.ManagerConfig{BackingDir: filepath.Join(t.TempDir(), "pgit")})
	testutil.FailErr(t, "new privategit manager", err)
	viewID := "view-" + adapter
	workerID := "worker-" + adapter
	t.Cleanup(func() {
		_ = mgr.ReleaseView(viewID)
	})
	if adapter == "eagercopy" {
		targetDir := filepath.Join(t.TempDir(), "materialized-wt")
		_, err = mgr.InitializeMaterializedSeed(t.Context(), privategit.MaterializedSeedConfig{
			ViewID: viewID, WorkerID: workerID, TrunkDir: trunkDir, TargetDir: targetDir,
		})
		testutil.FailErr(t, "initialize materialized seed", err)
		return mgr, workerID, targetDir
	}
	core, err := layeredfs.New(layeredfs.Config{
		ViewID: viewID, BackingDir: filepath.Join(t.TempDir(), "core-"+adapter), GitInterceptor: mgr,
		Roots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: trunkDir, IsPrimary: true}},
	})
	testutil.FailErr(t, "layeredfs.New", err)
	t.Cleanup(func() { _ = core.ReleaseView() })
	wtDoubleDir := filepath.Join(t.TempDir(), "unit-wt-double-"+adapter)
	testutil.FailErr(t, "mkdir wtDoubleDir", os.MkdirAll(wtDoubleDir, 0o755))
	readmeBytes, rErr := os.ReadFile(filepath.Join(trunkDir, "README.md"))
	testutil.FailErr(t, "read trunk README.md", rErr)
	testutil.FailErr(t, "seed wtDoubleDir README.md", os.WriteFile(filepath.Join(wtDoubleDir, "README.md"), readmeBytes, 0o644))
	testutil.FailErr(t, "MountedClaimWithBinding", mgr.MountedClaimWithBinding(privategit.MountedViewBinding{
		ViewID: viewID, WorkerID: workerID, RootID: "primary",
		TrunkDir: trunkDir, MountPath: wtDoubleDir, Mounted: true,
		Core: core, MountID: "unit-mount-" + adapter, Active: true,
	}))
	wtDir, finish, _, err := privategit.PrepareManagerViewOperation(t.Context(), mgr, trunkDir, workerID)
	testutil.FailErr(t, "PrepareManagerViewOperation", err)
	testutil.FailErr(t, "finish mounted setup", finish())
	return mgr, workerID, wtDir
}

func verifyWorkerWriteLegGitTools(t *testing.T, adapter string) {
	trunkDir := t.TempDir()
	gittest.Init(t, trunkDir)
	gittest.Run(t, trunkDir, "config", "user.name", "Test")
	gittest.Run(t, trunkDir, "config", "user.email", "test@example.com")
	testutil.FailErr(t, "write readme", os.WriteFile(filepath.Join(trunkDir, "README.md"), []byte("hello\n"), 0o644))
	gittest.Run(t, trunkDir, "add", "--", "README.md")
	gittest.Run(t, trunkDir, "commit", "-m", "initial")
	gittest.Run(t, trunkDir, "branch", "-M", "main")
	trunkHead := strings.TrimSpace(gittest.Run(t, trunkDir, "rev-parse", "HEAD"))

	mgr, workerID, wtDir := setupAdapterWorkerView(t, trunkDir, adapter)
	writeViewFile := func(rel, content string) {
		testutil.FailErr(t, "write worker file", os.WriteFile(filepath.Join(wtDir, rel), []byte(content), 0o644))
	}
	tc := nativefixture.Context(wtDir)
	tc.Identity.WorkerJobID = "round-two"
	tc.Source.WorkerBranchID = workerID
	tc.Source.WorkerBranchRoot = wtDir
	tc.Source.BranchWorkspace = testutil.CompleteBranchWorkspace{}
	boundary := nativefixture.Boundary(t)
	gitMgr := git.NewManagerAt(t.TempDir())

	writeViewFile("README.md", "hello worker\n")
	view, finish, err := tools.PrepareGitView(t.Context(), tc, mgr)
	testutil.FailErr(t, "prepare worker command", err)
	mutations := GitMutations{Git: gitMgr, Boundary: boundary, View: view}
	for _, other := range []string{"branch", "root"} {
		wrong := tc
		if other == "branch" {
			wrong.Source.WorkerBranchID = "other"
		} else {
			wrong.Source.ActiveRootID = "other"
		}
		if _, err := mutations.Operate(t.Context(), wrong, git.OperationRequest{Kind: "checkout", Branch: "main"}); !errors.Is(err, privategit.ErrIdentityMismatch) {
			t.Fatalf("changed %s reached Git: %v", other, err)
		}
	}
	asCommand := func(name string, run func() error) {
		t.Helper()
		testutil.FailErr(t, "git "+name, run())
	}
	runOp := func(req git.OperationRequest) {
		t.Helper()
		asCommand(req.Kind, func() error {
			_, opErr := mutations.Operate(t.Context(), tc, req)
			return opErr
		})
	}

	runOp(git.OperationRequest{Kind: "checkout", Branch: "worker-feature", Create: true})
	if out := gittest.Run(t, wtDir, "branch", "--show-current"); strings.TrimSpace(out) != "worker-feature" {
		t.Fatalf("checkout did not reach the view's repository: %q", out)
	}
	if out := gittest.Run(t, wtDir, "diff", "--", "README.md"); !strings.Contains(out, "+hello worker") {
		t.Fatalf("view repository missing worker edit: %s", out)
	}

	runOp(git.OperationRequest{Kind: "stash", Action: "save", Message: "wip-stash", Paths: []string{"README.md"}})
	if out := gittest.Run(t, wtDir, "stash", "list"); !strings.Contains(out, "wip-stash") {
		t.Fatalf("stash list missing entry: %s", out)
	}
	if got, err := os.ReadFile(filepath.Join(wtDir, "README.md")); err != nil || string(got) != "hello\n" {
		t.Fatalf("README.md after stash save = (%q, %v), want %q", got, err, "hello\n")
	}
	if status := strings.TrimSpace(gittest.Run(t, wtDir, "status", "--porcelain")); status != "" {
		t.Fatalf("status after stash save = %q, want clean", status)
	}
	runOp(git.OperationRequest{Kind: "stash", Action: "apply", Ref: "stash@{0}"})
	if got, err := os.ReadFile(filepath.Join(wtDir, "README.md")); err != nil || string(got) != "hello worker\n" {
		t.Fatalf("README.md after stash apply = (%q, %v), want %q", got, err, "hello worker\n")
	}
	if status := strings.TrimSpace(gittest.Run(t, wtDir, "status", "--porcelain")); !strings.Contains(status, "README.md") {
		t.Fatalf("status after stash apply = %q, want modified README.md", status)
	}
	runOp(git.OperationRequest{Kind: "stash", Action: "drop", Ref: "stash@{0}"})
	if out := strings.TrimSpace(gittest.Run(t, wtDir, "stash", "list")); out != "" {
		t.Fatalf("stash list after drop = %q, want empty", out)
	}

	verifyCommitAndRestore(t, tc, mutations, writeViewFile, asCommand)
	testutil.FailErr(t, "retain worker changes", finish())

	if gotTrunkHead := strings.TrimSpace(gittest.Run(t, trunkDir, "rev-parse", "HEAD")); gotTrunkHead != trunkHead {
		t.Fatalf("trunk HEAD mutated by worker write leg: got %s, want %s", gotTrunkHead, trunkHead)
	}
}

func verifyCommitAndRestore(t *testing.T, tc tools.ToolContext, mutations GitMutations, writeViewFile func(string, string), asCommand func(string, func() error)) {
	t.Helper()
	writeViewFile("README.md", "worker commit line\n")
	var staging git.CommitStaging
	asCommand("commit", func() (err error) {
		_, staging, err = mutations.Commit(t.Context(), tc, GitCommitRequest{Message: "worker commit", Paths: []string{"README.md"}})
		return err
	})
	if !slices.Contains(staging.Paths, "README.md") {
		t.Fatalf("committed paths = %v, want README.md", staging.Paths)
	}
	if got := gittest.Run(t, tc.Source.WorkerBranchRoot, "show", "HEAD:README.md"); got != "worker commit line\n" {
		t.Fatalf("committed README.md = %q", got)
	}

	writeViewFile("README.md", "dirty before restore\n")
	if got, err := os.ReadFile(filepath.Join(tc.Source.WorkerBranchRoot, "README.md")); err != nil || string(got) != "dirty before restore\n" {
		t.Fatalf("README.md before restore = (%q, %v), want dirty content", got, err)
	}
	var restored git.OperationResult
	asCommand("restore", func() (err error) {
		restored, err = mutations.Restore(t.Context(), tc, git.GitRestoreOpts{Paths: []string{"README.md"}})
		return err
	})
	if !slices.Contains(restored.Paths, "README.md") {
		t.Fatalf("restored paths = %v, want README.md", restored.Paths)
	}
	if got, err := os.ReadFile(filepath.Join(tc.Source.WorkerBranchRoot, "README.md")); err != nil || string(got) != "worker commit line\n" {
		t.Fatalf("README.md after restore = (%q, %v), want %q", got, err, "worker commit line\n")
	}
	if status := strings.TrimSpace(gittest.Run(t, tc.Source.WorkerBranchRoot, "status", "--porcelain")); status != "" {
		t.Fatalf("status after restore = %q, want clean", status)
	}
}

func TestWorkerGitRejectsUnbranchedWriteLegAndBlocksNativeGitInternalsWrite(t *testing.T) {
	dir := t.TempDir()
	gittest.Init(t, dir)
	tc := nativefixture.Context(dir)
	tc.Identity.WorkerJobID = "worker-unbranched"
	tc.Source.WorkerBranchRoot = ""

	refused := func(name string, tc tools.ToolContext) {
		t.Helper()
		_, opErr := GitMutations{Git: git.NewManagerAt(t.TempDir()), Boundary: nativefixture.Boundary(t)}.Operate(t.Context(), tc, git.OperationRequest{Kind: "checkout", Branch: "main"})
		var reject *toolrejection.ToolReject
		if !errors.As(opErr, &reject) || reject.Code != policycode.GitOperationPrecondition {
			t.Fatalf("%s: expected GIT_OPERATION_PRECONDITION, got %v", name, opErr)
		}
	}
	refused("no branch root", tc)
	branched := tc
	branched.Source.WorkerBranchRoot = dir
	branched.Source.BranchWorkspace = testutil.CompleteBranchWorkspace{}
	refused("a branch root but no prepared view", branched)

	for _, rel := range []string{".git/HEAD", ".git/index", ".git/config", ".git/hooks/pre-commit", ".git/refs/heads/main"} {
		if _, denied, err := tools.CheckNativeGitMetadataPath(rel, true); !denied || !errors.Is(err, privategit.ErrNativeToolGitMutationForbidden) {
			t.Fatalf("expected ErrNativeToolGitMutationForbidden for %s, got denied=%v err=%v", rel, denied, err)
		}
	}
}
