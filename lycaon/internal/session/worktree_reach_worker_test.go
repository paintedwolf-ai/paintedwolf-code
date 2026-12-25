package session_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorktreeReach_workerInheritance(t *testing.T) {
	sessionStore := storetest.New(t)
	repoDir := t.TempDir()
	testutil.FailErr(t, "write README", os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hello\n"), 0o644))
	gittest.InitCommit(t, repoDir, "init")
	if resolved, err := filepath.EvalSymlinks(repoDir); err == nil {
		repoDir = resolved
	}

	mock := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "ok"}}})
	mgr := session.NewHost(sessionStore, session.Models{Client: mock, Limits: settings.DefaultSessionLimits()}, toolstest.NewRegistry())
	reg := project.NewSQLRegistry(sessionStore.DB())
	proj, err := projecttest.CreateWithRoot(t.Context(), reg, repoDir)
	testutil.FailErr(t, "CreateWithRoot", err)
	mgr.SetProjectRegistry(reg)
	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{
		Posture:   api.SessionPostureBuild,
		ProjectID: proj.ID,
	}, proj.ID)
	testutil.FailErr(t, "create session", err)

	gm := git.NewManager()
	base, err := gm.Branch(t.Context(), repoDir)
	testutil.FailErr(t, "base branch", err)
	wtParent, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "eval wt parent", err)
	wtPath := filepath.Join(wtParent, "wt-"+sess.ID)
	branch := "session/" + sess.ID
	testutil.FailErr(t, "AddWorktree", gm.AddWorktree(t.Context(), repoDir, wtPath, branch, base))
	testutil.FailErr(t, "PutWorktreeBinding", sessionStore.Sessions.PutWorktreeBinding(t.Context(), store.WorktreeBinding{
		SessionID:    sess.ID,
		ProjectID:    proj.ID,
		RepoID:       "r-test",
		Toplevel:     repoDir,
		WorktreePath: wtPath,
		Branch:       branch,
		BaseBranch:   base,
	}))

	marker := "worker-src-only.txt"
	testutil.FailErr(t, "wt-only file", os.WriteFile(filepath.Join(wtPath, marker), []byte("from-wt\n"), 0o644))

	tctx, err := mgr.ToolContext.Build(t.Context(), sess, "", inject.Machine{})
	testutil.FailErr(t, "buildToolContext", err)
	if filepath.Clean(tctx.Source.Roots[0].Path) != filepath.Clean(wtPath) {
		t.Fatalf("substituted root = %q want %q", tctx.Source.Roots[0].Path, wtPath)
	}
	child, err := sessionStore.Sessions.CreateChild(t.Context(), sess, api.SpawnChildRequest{AgentType: "implementer", Prompt: "edit"})
	testutil.FailErr(t, "CreateChild", err)
	childCtx, err := mgr.ToolContext.Build(t.Context(), child, "", inject.Machine{})
	testutil.FailErr(t, "build child ToolContext", err)
	if filepath.Clean(childCtx.Source.Roots[0].Path) != filepath.Clean(wtPath) {
		t.Fatalf("child root = %q want inherited worktree %q", childCtx.Source.Roots[0].Path, wtPath)
	}

	// Go through the real worker queue, branch claim, completion, and landing path.
	services := worker.NewSQLServices(sessionStore.DB(), 2)
	q := services.Queue
	dataDir := testbaseline.DataDir(t, sessionStore.DB())
	q.Branches.SetProjectStore(reg)
	q.Branches.SetBaselineStore(sourceledger.New(sessionStore.DB(), filepath.Join(dataDir, "source-content"), sourceledger.Timing{}).Baselines)
	ws := workspace.NewManager(filepath.Join(dataDir, "worker-branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	q.Branches.SetWorkerWorkspaceManager(ws)

	projScope := project.ScopeFromToolContext(tctx.Identity.ProjectID, tctx.Source.ActiveRootID, tctx.Source.Roots, tctx.ActiveRootPath())
	task := api.WorkerTask{
		ID:              "job-reach",
		ParentSessionID: sess.ID,
		ChildSessionID:  child.ID,
		AgentType:       "implementer",
		Prompt:          "edit",
		Brief:           "edit",
		Scope:           &api.TaskScope{Mode: api.TaskScopeModeWrite},
		ProjectID:       projScope.ProjectID,
		WorkspaceRootID: projScope.WorkspaceRootID,
		WorkspacePath:   projScope.WorkspacePath,
		ExecutionTarget: api.ExecutionTargetLocal,
	}
	testutil.FailErr(t, "ApplyEnqueueDefaults", worker.ApplyEnqueueDefaults(&task, projScope, worker.DefaultWorkersConfig()))
	_, err = q.Enqueue(t.Context(), task)
	testutil.FailErr(t, "Enqueue", err)

	claimed, err := q.ClaimNext(t.Context(), worker.ClaimRequest{
		ProjectID:       proj.ID,
		ClaimedBy:       "test",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "ClaimNext", err)
	branched, err := q.Branches.ClaimWorkerBranch(t.Context(), claimed.ID)
	testutil.FailErr(t, "ClaimWorkerBranch", err)
	branched.ClaimToken = claimed.ClaimToken

	data, err := os.ReadFile(filepath.Join(branched.WorkspaceRoot, marker))
	testutil.FailErr(t, "read worktree-only marker in worker branch", err)
	if string(data) != "from-wt\n" {
		t.Fatalf("overlay content = %q want from-wt", data)
	}
	testutil.FailErr(t, "write worker edit", os.WriteFile(filepath.Join(branched.WorkspaceRoot, "worker-landed.txt"), []byte("landed\n"), 0o644))
	won, err := q.Complete(t.Context(), branched, api.WorkerResult{Status: "complete"})
	testutil.FailErr(t, "Complete", err)
	if !won {
		t.Fatal("Complete did not win")
	}

	mergeSvc := &worker.MergeService{
		Queue:     q,
		Branches:  q.Branches,
		Store:     services.Promotions,
		Workspace: ws,
		Projects:  reg,
		DataDir:   dataDir,
	}
	_, err = mergeSvc.PromoteOverlay(t.Context(), sess.ID, branched.ID, api.PromoteOverlayInput{})
	testutil.FailErr(t, "PromoteOverlay", err)

	if _, err := os.Stat(filepath.Join(wtPath, "worker-landed.txt")); err != nil {
		t.Fatalf("worker edit did not land in chat worktree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repoDir, "worker-landed.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worker edit must not land in project folder: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repoDir, marker)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("marker must not exist in user folder")
	}
}
