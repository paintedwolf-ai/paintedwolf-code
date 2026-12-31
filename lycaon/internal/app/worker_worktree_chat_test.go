package app

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/app/configuration"
	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerplan"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type worktreeChatWorkerFixture struct {
	cfg        configuration.Config
	app        *ServeApp
	repoDir    string
	foreignDir string
	wtPath     string
	proj       *project.Project
	sess       *wire.Session
}

func initWorktreeChatRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	testutil.FailErr(t, "write README", os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644))
	gittest.InitCommit(t, dir, "init")
	abs, err := filepath.EvalSymlinks(dir)
	if err != nil {
		abs, err = filepath.Abs(dir)
		testutil.FailErr(t, "abs repo", err)
	}
	return abs
}

func newWorktreeChatWorkerFixture(t *testing.T, withForeign bool) *worktreeChatWorkerFixture {
	t.Helper()
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")

	cfg := testBuildConfig(t, configlayout.FindModuleRoot())
	app, err := Build(t.Context(), cfg)
	testutil.FailErr(t, "Build", err)
	t.Cleanup(func() {
		if app != nil {
			_ = app.Close()
		}
	})

	repoDir := initWorktreeChatRepo(t)
	reg := app.projects.(*project.SQLRegistry)
	proj, err := projecttest.CreateWithRoot(t.Context(), reg, repoDir)
	testutil.FailErr(t, "CreateWithRoot", err)

	var foreignDir string
	if withForeign {
		foreignDir = initWorktreeChatRepo(t)
		_, err = reg.AttachRoot(t.Context(), proj.ID, project.AttachRootParams{Path: foreignDir})
		testutil.FailErr(t, "AttachRoot", err)
		proj, err = reg.Get(t.Context(), proj.ID)
		testutil.FailErr(t, "reload project", err)
	}

	sess, err := app.Sessions.Store.Sessions.Create(t.Context(), wire.CreateSessionRequest{
		Posture:   wire.SessionPostureBuild,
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
	testutil.FailErr(t, "PutWorktreeBinding", app.Sessions.Store.Sessions.PutWorktreeBinding(t.Context(), store.WorktreeBinding{
		SessionID:    sess.ID,
		ProjectID:    proj.ID,
		RepoID:       "r-test",
		Toplevel:     repoDir,
		WorktreePath: wtPath,
		Branch:       branch,
		BaseBranch:   base,
	}))

	// File that exists ONLY in the chat's worktree, never in the project folder.
	testutil.FailErr(t, "write wt-only.txt", os.WriteFile(filepath.Join(wtPath, "wt-only.txt"), []byte("only-in-worktree\n"), 0o644))
	if withForeign {
		testutil.FailErr(t, "write foreign-only.txt", os.WriteFile(filepath.Join(foreignDir, "foreign-only.txt"), []byte("in-foreign-root\n"), 0o644))
	}

	return &worktreeChatWorkerFixture{
		cfg:        cfg,
		app:        app,
		repoDir:    repoDir,
		foreignDir: foreignDir,
		wtPath:     wtPath,
		proj:       proj,
		sess:       sess,
	}
}

func (f *worktreeChatWorkerFixture) restart(t *testing.T) {
	t.Helper()
	testutil.FailErr(t, "Close app before restart", f.app.Close())
	reopened, err := Build(t.Context(), f.cfg)
	testutil.FailErr(t, "Build after restart", err)
	f.app = reopened
	t.Cleanup(func() {
		if reopened != nil {
			_ = reopened.Close()
		}
	})
}

func (f *worktreeChatWorkerFixture) runTool(t *testing.T, toolName, callID string, args map[string]any) (string, *tools.ToolInvocationOut, error) {
	t.Helper()
	tctx, err := f.app.Sessions.Manager.ToolContext.Build(t.Context(), f.sess, toolprofiles.DefaultToolProfileID, inject.Machine{})
	testutil.FailErr(t, "ToolContext.Build", err)
	effects := &tools.ToolInvocationOut{}
	tctx.Identity.ToolCallID = callID
	tctx.Effects.Out = effects
	out, err := f.app.ToolRegistry.Run(t.Context(), toolName, args, tctx)
	return out, effects, err
}

func (f *worktreeChatWorkerFixture) claimNextAndBranch(t *testing.T, wantJobID string) *wire.WorkerTask {
	t.Helper()
	claimed, err := f.app.Workers.Queue.ClaimNext(t.Context(), worker.ClaimRequest{
		ProjectID:       f.proj.ID,
		ClaimedBy:       "test-runner",
		ExecutionTarget: wire.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "ClaimNext", err)
	if claimed == nil {
		t.Fatalf("ClaimNext returned nil, want job %s", wantJobID)
	}
	if wantJobID != "" && claimed.ID != wantJobID {
		t.Fatalf("ClaimNext returned %s, want %s", claimed.ID, wantJobID)
	}
	if strings.TrimSpace(claimed.ChildSessionID) == "" {
		child, err := f.app.Sessions.Store.Sessions.CreateChild(t.Context(), f.sess, wire.SpawnChildRequest{
			AgentType: claimed.AgentType,
			Prompt:    claimed.Prompt,
		})
		testutil.FailErr(t, "CreateChild", err)
		testutil.FailErr(t, "SetChildSessionID", f.app.Workers.Queue.SetChildSessionID(t.Context(), claimed.ID, child.ID))
		claimed.ChildSessionID = child.ID
	}
	branched, err := f.app.Workers.Queue.Branches.ClaimWorkerBranch(t.Context(), claimed.ID)
	testutil.FailErr(t, "ClaimWorkerBranch", err)
	branched.ClaimToken = claimed.ClaimToken
	branched.ChildSessionID = claimed.ChildSessionID
	return branched
}

func (f *worktreeChatWorkerFixture) completeAndHandle(t *testing.T, task *wire.WorkerTask) string {
	t.Helper()
	won, err := f.app.Workers.Queue.Complete(t.Context(), task, wire.WorkerResult{Status: "complete", Summary: "done"})
	testutil.FailErr(t, "Complete", err)
	if !won {
		t.Fatalf("Complete did not win for job %s", task.ID)
	}
	names, ok, err := f.app.Workers.Records.NamesByJob(t.Context(), task.ID)
	testutil.FailErr(t, "NamesByJob", err)
	if !ok || strings.TrimSpace(names.Handle) == "" {
		t.Fatalf("NamesByJob(%s) = %+v, ok=%v; want result handle", task.ID, names, ok)
	}
	// The chat has the result, so the worker may begin its next round.
	testutil.FailErr(t, "MarkOutcomeDelivered", f.app.Workers.Queue.MarkOutcomeDelivered(t.Context(), task.ID))
	return names.Handle
}

func worktreeBrief(goal string) map[string]any {
	return map[string]any{
		"goal":      goal,
		"done_when": []any{"Return grounded results."},
	}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestWorktreeChatWorker_RealPath(t *testing.T) {
	testutil.SkipIfShort(t, "assembles the full app graph with real git worktrees and worker branches")

	t.Run("single_root_write_worker_sees_worktree_and_lands_in_worktree", testWorktreeChatSingleRoot)
	t.Run("multi_root_project_bound_and_unbound_folders", testWorktreeChatMultiRoot)
	t.Run("reader_worker_with_branch", testWorktreeChatReaderWithBranch)
	t.Run("stacked_worker_on_another_workers_result", testWorktreeChatStackedWorker)
	t.Run("across_restart_before_claim_and_before_promote", testWorktreeChatAcrossRestart)
	t.Run("changing_chat_worktree_after_enqueue_does_not_move_job", testWorktreeChatRebindAfterEnqueue)
	t.Run("worker_second_round_stays_on_worktree", testWorktreeChatSecondRound)
	t.Run("removed_worktree_meanwhile_keeps_result_and_refuses_landing", testWorktreeChatRemovedWorktree)
	t.Run("result_of_a_removed_worktree_lands_in_the_next_one", testWorktreeChatResultOutlivesWorktree)
	t.Run("pre_repair_unstarted_job_corrected_at_claim", testWorktreeChatPreRepairUnstarted)
	t.Run("worktree_bound_after_finish_refuses", testWorktreeChatBoundAfterFinish)
	t.Run("folder_attached_after_landing_keeps_the_worker_and_its_result", testWorktreeChatFolderAttachedAfterLanding)
	t.Run("folder_attached_while_a_base_is_open_joins_the_next_worker", testWorktreeChatFolderAttachedWhileBaseIsOpen)
	t.Run("two_folder_untouched_missing_lands", testWorktreeChatTwoFolderUntouchedMissingLands)
	t.Run("two_folder_touched_missing_refuses_and_keeps", testWorktreeChatTwoFolderTouchedMissingRefuses)
	t.Run("two_folder_untouched_moved_lands", testWorktreeChatTwoFolderUntouchedMovedLands)
	t.Run("two_folder_touched_moved_refuses_and_keeps", testWorktreeChatTwoFolderTouchedMovedRefuses)
	t.Run("round2_after_landing_and_chat_switch_uses_new_worktree", testWorktreeChatRound2AfterSwitchToWorktreeB)
	t.Run("round2_with_unlanded_work_after_chat_switch_refuses", testWorktreeChatRound2WithUnlandedWorkAfterSwitchRefuses)
	t.Run("round3_unlanded_then_zero_edit_then_switch_refuses", testWorktreeChatRound3UnlandedThenZeroEditThenSwitchRefuses)
	t.Run("round3_rejected_then_reset_zero_edit_then_switch_runs_in_B", testWorktreeChatRound3RejectedThenResetZeroEditThenSwitchRunsInB)
	t.Run("damaged_lane_metadata_refuses_with_actionable_code", testWorktreeChatDamagedLaneMetadataRefuses)
	t.Run("stacked_worker_round1_rejected_round2_keeps_base_changes", testWorktreeChatStackedRound1RejectedKeepsBaseChanges)
	t.Run("stacked_worker_zero_edit_switch_refuses_naming_unlanded_base", testWorktreeChatStackedZeroEditSwitchRefusesUnlandedBase)
	t.Run("stacked_worker_zero_edit_switch_after_base_landed_runs_in_B", testWorktreeChatStackedZeroEditSwitchAfterBaseLandedRunsInB)
	t.Run("stacked_worker_base_landed_and_closed_next_round_runs", testWorktreeChatStackedBaseLandedAndClosedRuns)
	t.Run("stacked_worker_base_open_and_closed_keeps_base", testWorktreeChatStackedBaseOpenAndClosedKeepsBase)
	t.Run("planned_worker_with_base_records_base_dependency", testWorktreeChatPlannedWorkerWithBaseKeepsBase)
	t.Run("stacked_child_with_open_parent_validates_parent_folder", testWorktreeChatStackedOpenParentValidatesParentFolder)
	t.Run("stacked_round2_after_zero_edit_tracks_base_on_reject", testWorktreeChatStackedRound2TracksBaseOnReject)
	t.Run("stacked_round2_after_zero_edit_tracks_base_on_land_and_clears_on_fresh_lane", testWorktreeChatStackedRound2TracksBaseOnLandAndClearsOnFreshLane)
	t.Run("damaged_workspace_roots_refused_at_claim_and_landing", testWorktreeChatDamagedWorkspaceRootsRefusedAtClaimAndLanding)
	t.Run("stacked_zero_edit_after_base_rejected_recreates_lane_and_drops_dependency", testWorktreeChatStackedZeroEditAfterBaseRejectedRecreatesLane)
	t.Run("checkpoint_belongs_to_its_folders_build_review_and_legacy_fallback", testWorktreeChatCheckpointBelongsToItsFolders)
}

func requireWorktreeRejectCode(t *testing.T, err error, want policycode.Code) *toolrejection.ToolReject {
	t.Helper()
	rej := toolrejection.AsToolReject(err)
	if rej == nil || rej.Code != want {
		t.Fatalf("error = %v (reject=%+v), want code %s", err, rej, want)
	}
	return rej
}

func testWorktreeChatSingleRoot(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, false)
	out, effects, err := f.runTool(t, "task", "call-single-1", map[string]any{
		"agent_type": "implementer",
		"name":       "wt-writer",
		"scope":      map[string]any{"mode": "write"},
		"brief":      worktreeBrief("add worker-edit.txt"),
	})
	if err != nil {
		t.Fatalf("task tool refused worker in worktree chat: %v (out=%s)", err, out)
	}
	if effects.Dispatch == nil || effects.Dispatch.WorkerID == "" {
		t.Fatalf("task tool produced no dispatch: out=%s", out)
	}
	jobID := effects.Dispatch.WorkerID

	claimed := f.claimNextAndBranch(t, jobID)
	if !fileExists(filepath.Join(claimed.WorkspaceRoot, "wt-only.txt")) {
		t.Errorf("write worker branch did NOT see wt-only.txt from chat worktree (branch=%s, wt=%s, proj=%s)", claimed.WorkspaceRoot, f.wtPath, f.repoDir)
	}

	testutil.FailErr(t, "write worker-edit.txt", os.WriteFile(filepath.Join(claimed.WorkspaceRoot, "worker-edit.txt"), []byte("from-worker\n"), 0o644))
	handle := f.completeAndHandle(t, claimed)

	if _, _, prevErr := f.runTool(t, "preview_overlay", "call-single-preview", map[string]any{"overlay_id": handle}); prevErr != nil {
		t.Fatalf("preview_overlay failed: %v", prevErr)
	}
	if _, _, promErr := f.runTool(t, "promote_overlay", "call-single-promote", map[string]any{"overlay_id": handle}); promErr != nil {
		t.Fatalf("promote_overlay failed: %v", promErr)
	}

	if !fileExists(filepath.Join(f.wtPath, "worker-edit.txt")) {
		t.Errorf("worker-edit.txt did NOT land in chat worktree %s", f.wtPath)
	}
	if fileExists(filepath.Join(f.repoDir, "worker-edit.txt")) {
		t.Errorf("worker-edit.txt wrongly landed in project folder %s", f.repoDir)
	}
}

func testWorktreeChatMultiRoot(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, true)
	out, effects, err := f.runTool(t, "task", "call-multi-1", map[string]any{
		"agent_type": "implementer",
		"name":       "multi-writer",
		"scope":      map[string]any{"mode": "write"},
		"brief":      worktreeBrief("edit in multi-root project"),
	})
	if err != nil {
		t.Fatalf("task tool refused multi-root worker: %v (out=%s)", err, out)
	}
	claimed := f.claimNextAndBranch(t, effects.Dispatch.WorkerID)

	branchRoots, err := workspace.BranchRootRefs(claimed.WorkspaceRoot)
	testutil.FailErr(t, "BranchRootRefs", err)
	var primarySub, foreignSub string
	for _, r := range branchRoots {
		if r.IsPrimary {
			primarySub = r.Path
		} else {
			foreignSub = r.Path
		}
	}
	if !fileExists(filepath.Join(primarySub, "wt-only.txt")) {
		t.Errorf("multi-root worker did NOT see wt-only.txt in primary root")
	}
	if !fileExists(filepath.Join(foreignSub, "foreign-only.txt")) {
		t.Errorf("multi-root worker did NOT see foreign-only.txt in foreign root")
	}

	testutil.FailErr(t, "write primary edit", os.WriteFile(filepath.Join(primarySub, "multi-primary-edit.txt"), []byte("primary\n"), 0o644))
	testutil.FailErr(t, "write foreign edit", os.WriteFile(filepath.Join(foreignSub, "multi-foreign-edit.txt"), []byte("foreign\n"), 0o644))
	handle := f.completeAndHandle(t, claimed)

	if _, _, promErr := f.runTool(t, "promote_overlay", "call-multi-promote", map[string]any{"overlay_id": handle}); promErr != nil {
		t.Fatalf("promote_overlay failed: %v", promErr)
	}
	if !fileExists(filepath.Join(f.wtPath, "multi-primary-edit.txt")) {
		t.Errorf("multi-primary-edit.txt did NOT land in worktree %s", f.wtPath)
	}
	if fileExists(filepath.Join(f.repoDir, "multi-primary-edit.txt")) {
		t.Errorf("multi-primary-edit.txt wrongly landed in project folder %s", f.repoDir)
	}
	if !fileExists(filepath.Join(f.foreignDir, "multi-foreign-edit.txt")) {
		t.Errorf("multi-foreign-edit.txt did NOT land in foreign folder %s", f.foreignDir)
	}
}

func testWorktreeChatReaderWithBranch(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, false)
	_, eff1, err := f.runTool(t, "task", "call-rev-parent", map[string]any{
		"agent_type": "implementer",
		"name":       "rev-parent-writer",
		"scope":      map[string]any{"mode": "write"},
		"brief":      worktreeBrief("write parent.txt"),
	})
	testutil.FailErr(t, "spawn parent", err)
	parentClaimed := f.claimNextAndBranch(t, eff1.Dispatch.WorkerID)
	testutil.FailErr(t, "write parent.txt", os.WriteFile(filepath.Join(parentClaimed.WorkspaceRoot, "parent.txt"), []byte("from-parent\n"), 0o644))
	parentHandle := f.completeAndHandle(t, parentClaimed)

	revOut, revEff, revErr := f.runTool(t, "task", "call-review-1", map[string]any{
		"agent_type": "repo-researcher",
		"name":       "wt-reviewer",
		"scope":      map[string]any{"mode": "read"},
		"review_of":  parentHandle,
		"brief":      worktreeBrief("review parent.txt"),
	})
	if revErr != nil {
		t.Fatalf("task tool refused reviewer: %v (out=%s)", revErr, revOut)
	}
	revClaimed := f.claimNextAndBranch(t, revEff.Dispatch.WorkerID)
	if !fileExists(filepath.Join(revClaimed.WorkspaceRoot, "wt-only.txt")) {
		t.Errorf("reviewer with branch did NOT see wt-only.txt from chat worktree")
	}
	if !fileExists(filepath.Join(revClaimed.WorkspaceRoot, "parent.txt")) {
		t.Errorf("reviewer with branch did NOT see parent.txt from sealed result")
	}
	_, _ = f.app.Workers.Queue.Complete(t.Context(), revClaimed, wire.WorkerResult{Status: "complete", Summary: "reviewed"})
}

func testWorktreeChatStackedWorker(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, false)
	_, eff1, err := f.runTool(t, "task", "call-stack-parent", map[string]any{
		"agent_type": "implementer",
		"name":       "parent-writer",
		"scope":      map[string]any{"mode": "write"},
		"brief":      worktreeBrief("write parent.txt"),
	})
	testutil.FailErr(t, "spawn parent", err)
	parentClaimed := f.claimNextAndBranch(t, eff1.Dispatch.WorkerID)
	testutil.FailErr(t, "write parent.txt", os.WriteFile(filepath.Join(parentClaimed.WorkspaceRoot, "parent.txt"), []byte("from-parent\n"), 0o644))
	parentHandle := f.completeAndHandle(t, parentClaimed)

	stackOut, stackEff, stackErr := f.runTool(t, "task", "call-stack-child", map[string]any{
		"agent_type": "implementer",
		"name":       "stacked-writer",
		"scope":      map[string]any{"mode": "write", "base_overlay_id": parentHandle},
		"brief":      worktreeBrief("write child.txt stacked on parent"),
	})
	if stackErr != nil {
		t.Fatalf("task tool refused stacked worker: %v (out=%s)", stackErr, stackOut)
	}
	stackClaimed := f.claimNextAndBranch(t, stackEff.Dispatch.WorkerID)
	if !fileExists(filepath.Join(stackClaimed.WorkspaceRoot, "wt-only.txt")) {
		t.Errorf("stacked worker did NOT see wt-only.txt from chat worktree")
	}
	if !fileExists(filepath.Join(stackClaimed.WorkspaceRoot, "parent.txt")) {
		t.Errorf("stacked worker did NOT see parent.txt from parent result")
	}

	testutil.FailErr(t, "write child.txt", os.WriteFile(filepath.Join(stackClaimed.WorkspaceRoot, "child.txt"), []byte("from-child\n"), 0o644))
	childHandle := f.completeAndHandle(t, stackClaimed)

	_, _, promParentErr := f.runTool(t, "promote_overlay", "call-stack-promote-parent", map[string]any{"overlay_id": parentHandle})
	testutil.FailErr(t, "promote parent", promParentErr)
	_, _, promChildErr := f.runTool(t, "promote_overlay", "call-stack-promote-child", map[string]any{"overlay_id": childHandle})
	testutil.FailErr(t, "promote child", promChildErr)

	if !fileExists(filepath.Join(f.wtPath, "parent.txt")) || !fileExists(filepath.Join(f.wtPath, "child.txt")) {
		t.Errorf("stacked changes did NOT land in worktree")
	}
	if fileExists(filepath.Join(f.repoDir, "parent.txt")) || fileExists(filepath.Join(f.repoDir, "child.txt")) {
		t.Errorf("stacked changes wrongly landed in project folder")
	}
}

func testWorktreeChatAcrossRestart(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, false)
	_, effects, err := f.runTool(t, "task", "call-restart-1", map[string]any{
		"agent_type": "implementer",
		"name":       "restart-writer",
		"scope":      map[string]any{"mode": "write"},
		"brief":      worktreeBrief("write after-restart.txt"),
	})
	testutil.FailErr(t, "spawn before restart", err)
	jobID := effects.Dispatch.WorkerID

	f.restart(t)
	claimed := f.claimNextAndBranch(t, jobID)
	if !fileExists(filepath.Join(claimed.WorkspaceRoot, "wt-only.txt")) {
		t.Errorf("worker claimed after restart did NOT see wt-only.txt")
	}

	testutil.FailErr(t, "write after-restart.txt", os.WriteFile(filepath.Join(claimed.WorkspaceRoot, "after-restart.txt"), []byte("after-restart\n"), 0o644))
	handle := f.completeAndHandle(t, claimed)

	f.restart(t)
	if _, _, promErr := f.runTool(t, "promote_overlay", "call-restart-promote", map[string]any{"overlay_id": handle}); promErr != nil {
		t.Fatalf("promote_overlay after restart #2 failed: %v", promErr)
	}
	if !fileExists(filepath.Join(f.wtPath, "after-restart.txt")) {
		t.Errorf("after-restart.txt did NOT land in worktree %s", f.wtPath)
	}
	if fileExists(filepath.Join(f.repoDir, "after-restart.txt")) {
		t.Errorf("after-restart.txt wrongly landed in project folder %s", f.repoDir)
	}
}

func testWorktreeChatRebindAfterEnqueue(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, false)
	_, effects, err := f.runTool(t, "task", "call-rebind-1", map[string]any{
		"agent_type": "implementer",
		"name":       "rebind-writer",
		"scope":      map[string]any{"mode": "write"},
		"brief":      worktreeBrief("write stayed-on-wt1.txt"),
	})
	testutil.FailErr(t, "spawn before rebind", err)
	jobID := effects.Dispatch.WorkerID

	gm := git.NewManager()
	base, err := gm.Branch(t.Context(), f.repoDir)
	testutil.FailErr(t, "base branch", err)
	wt2Parent, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "eval wt2 parent", err)
	wt2 := filepath.Join(wt2Parent, "wt2-"+f.sess.ID)
	branch2 := "session/" + f.sess.ID + "-next"
	testutil.FailErr(t, "AddWorktree wt2", gm.AddWorktree(t.Context(), f.repoDir, wt2, branch2, base))
	testutil.FailErr(t, "write wt2-only.txt", os.WriteFile(filepath.Join(wt2, "wt2-only.txt"), []byte("second-wt\n"), 0o644))
	testutil.FailErr(t, "rebind session worktree", f.app.Sessions.Store.Sessions.PutWorktreeBinding(t.Context(), store.WorktreeBinding{
		SessionID:    f.sess.ID,
		ProjectID:    f.proj.ID,
		RepoID:       "r-test",
		Toplevel:     f.repoDir,
		WorktreePath: wt2,
		Branch:       branch2,
		BaseBranch:   base,
	}))

	claimed := f.claimNextAndBranch(t, jobID)
	if !fileExists(filepath.Join(claimed.WorkspaceRoot, "wt-only.txt")) {
		t.Errorf("worker lost original worktree file wt-only.txt after chat rebind")
	}
	if fileExists(filepath.Join(claimed.WorkspaceRoot, "wt2-only.txt")) {
		t.Errorf("worker moved onto rebound worktree wt2")
	}

	testutil.FailErr(t, "write stayed-on-wt1.txt", os.WriteFile(filepath.Join(claimed.WorkspaceRoot, "stayed-on-wt1.txt"), []byte("wt1\n"), 0o644))
	handle := f.completeAndHandle(t, claimed)
	_, _, promErr := f.runTool(t, "promote_overlay", "call-rebind-promote", map[string]any{"overlay_id": handle})
	requireWorktreeRejectCode(t, promErr, policycode.OverlayPromoteTargetMismatch)
	for _, dir := range []string{f.wtPath, wt2, f.repoDir} {
		if fileExists(filepath.Join(dir, "stayed-on-wt1.txt")) {
			t.Errorf("a refused landing wrote stayed-on-wt1.txt in %s", dir)
		}
	}
}

func testWorktreeChatSecondRound(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, false)
	_, eff1, err := f.runTool(t, "task", "call-r2-1", map[string]any{
		"agent_type": "implementer",
		"name":       "two-round-writer",
		"scope":      map[string]any{"mode": "write"},
		"brief":      worktreeBrief("write round1.txt"),
	})
	testutil.FailErr(t, "spawn round 1", err)
	r1 := f.claimNextAndBranch(t, eff1.Dispatch.WorkerID)
	if !fileExists(filepath.Join(r1.WorkspaceRoot, "wt-only.txt")) {
		t.Errorf("round 1 did NOT see wt-only.txt")
	}
	testutil.FailErr(t, "write round1.txt", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "round1.txt"), []byte("r1\n"), 0o644))
	h1 := f.completeAndHandle(t, r1)
	_, _, err = f.runTool(t, "promote_overlay", "call-r2-prom1", map[string]any{"overlay_id": h1})
	testutil.FailErr(t, "promote round 1", err)
	first, ok, err := f.app.Workers.Records.RoundByJob(t.Context(), r1.ID)
	testutil.FailErr(t, "read first round", err)
	if !ok || first.SettledAt == "" {
		t.Fatalf("first round not settled: %+v", first)
	}
	actor := workerrecords.Actor{SessionID: f.sess.ID, Role: workerrecords.RoleCoordinator, PrincipalID: f.sess.ID}
	prep, ok, err := f.app.Workers.Records.LatestPreparation(t.Context(), actor, first.WorkerID)
	testutil.FailErr(t, "read previous lane", err)
	if !ok || prep.PreparationRef == "" {
		t.Fatalf("missing prepared lane: %+v", prep)
	}

	tctxR2, err := f.app.Sessions.Manager.ToolContext.Build(t.Context(), f.sess, toolprofiles.DefaultToolProfileID, inject.Machine{})
	testutil.FailErr(t, "ToolContext.Build round 2", err)
	eff2 := &tools.ToolInvocationOut{}
	tctxR2.Identity.ToolCallID = "call-r2-2"
	tctxR2.Effects.Out = eff2
	tctxR2.Turn.TurnWorkerRoster = tools.TurnWorkerRoster{Known: true, Rounds: map[string]int64{"two-round-writer": 1}}
	_, err = f.app.ToolRegistry.Run(t.Context(), "instruct_worker", map[string]any{
		"worker":       "two-round-writer",
		"instructions": "Now write round2.txt alongside round1.txt.",
	}, tctxR2)
	testutil.FailErr(t, "instruct_worker round 2", err)

	r2 := f.claimNextAndBranch(t, eff2.Dispatch.WorkerID)
	second, ok, err := f.app.Workers.Records.RoundByJob(t.Context(), r2.ID)
	testutil.FailErr(t, "read follow-up round", err)
	if !ok || second.WorkerID != first.WorkerID || second.Ordinal != first.Ordinal+1 || !r2.EffectiveScope().IsWrite() {
		t.Fatalf("follow-up write round = %+v, first = %+v", second, first)
	}
	if !fileExists(filepath.Join(r2.WorkspaceRoot, "wt-only.txt")) {
		t.Errorf("round 2 did NOT see wt-only.txt")
	}
	if !fileExists(filepath.Join(r2.WorkspaceRoot, "round1.txt")) {
		t.Errorf("round 2 did NOT see round1.txt landed in worktree")
	}
	testutil.FailErr(t, "write round2.txt", os.WriteFile(filepath.Join(r2.WorkspaceRoot, "round2.txt"), []byte("r2\n"), 0o644))
	h2 := f.completeAndHandle(t, r2)
	_, _, err = f.runTool(t, "promote_overlay", "call-r2-prom2", map[string]any{"overlay_id": h2})
	testutil.FailErr(t, "promote round 2", err)

	if !fileExists(filepath.Join(f.wtPath, "round2.txt")) {
		t.Errorf("round2.txt did NOT land in chat worktree %s", f.wtPath)
	}
	if fileExists(filepath.Join(f.repoDir, "round2.txt")) {
		t.Errorf("round2.txt wrongly landed in project folder %s", f.repoDir)
	}
}

func testWorktreeChatRemovedWorktree(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, false)
	_, eff, err := f.runTool(t, "task", "call-rmwt-1", map[string]any{
		"agent_type": "implementer",
		"name":       "rmwt-writer",
		"scope":      map[string]any{"mode": "write"},
		"brief":      worktreeBrief("write rmwt-edit.txt"),
	})
	testutil.FailErr(t, "spawn", err)
	claimed := f.claimNextAndBranch(t, eff.Dispatch.WorkerID)
	testutil.FailErr(t, "write rmwt-edit.txt", os.WriteFile(filepath.Join(claimed.WorkspaceRoot, "rmwt-edit.txt"), []byte("kept\n"), 0o644))
	handle := f.completeAndHandle(t, claimed)

	tctxBeforeRemoval, err := f.app.Sessions.Manager.ToolContext.Build(t.Context(), f.sess, toolprofiles.DefaultToolProfileID, inject.Machine{})
	testutil.FailErr(t, "ToolContext.Build before removal", err)
	tctxBeforeRemoval.Identity.ToolCallID = "call-rmwt-promote"
	tctxBeforeRemoval.Effects.Out = &tools.ToolInvocationOut{}

	testutil.FailErr(t, "remove worktree", os.RemoveAll(f.wtPath))

	if _, err := f.app.Sessions.Manager.ToolContext.Build(t.Context(), f.sess, toolprofiles.DefaultToolProfileID, inject.Machine{}); !errors.Is(err, sessionscope.ErrWorktreeStale) {
		t.Errorf("ToolContext.Build after worktree removal = %v, want ErrWorktreeStale", err)
	}
	_, promErr := f.app.ToolRegistry.Run(t.Context(), "promote_overlay", map[string]any{"overlay_id": handle}, tctxBeforeRemoval)
	rej := requireWorktreeRejectCode(t, promErr, policycode.OverlayPromoteTargetUnavailable)
	if rej.Data["root_status"] != "missing" {
		t.Errorf("reject root_status = %v, want missing", rej.Data["root_status"])
	}
	if fileExists(f.wtPath) {
		t.Errorf("promote_overlay recreated removed worktree %s", f.wtPath)
	}
	if fileExists(filepath.Join(f.repoDir, "rmwt-edit.txt")) {
		t.Errorf("rmwt-edit.txt wrongly landed in project folder %s", f.repoDir)
	}
	kept, ok := f.app.Workers.Tasks.Get(claimed.ID)
	if !ok || kept == nil || kept.MergeStatus != wire.WorkerMergeStatusPending {
		t.Errorf("worker result was not kept pending: ok=%v task=%+v", ok, kept)
	}
}

func testWorktreeChatPreRepairUnstarted(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, false)
	_, eff, err := f.runTool(t, "task", "call-prerep-unstarted", map[string]any{
		"agent_type": "implementer",
		"name":       "prerep-unstarted",
		"scope":      map[string]any{"mode": "write"},
		"brief":      worktreeBrief("write prerep-unstarted.txt"),
	})
	testutil.FailErr(t, "spawn", err)
	jobID := eff.Dispatch.WorkerID

	_, err = f.app.DB.ExecContext(t.Context(), `UPDATE worker_jobs SET workspace_roots_json = '', workspace_path = ? WHERE id = ?`, f.repoDir, jobID)
	testutil.FailErr(t, "simulate pre-repair row", err)

	claimed := f.claimNextAndBranch(t, jobID)
	if !fileExists(filepath.Join(claimed.WorkspaceRoot, "wt-only.txt")) {
		t.Errorf("unstarted pre-repair job was not corrected at claim to see wt-only.txt")
	}
	testutil.FailErr(t, "write prerep-unstarted.txt", os.WriteFile(filepath.Join(claimed.WorkspaceRoot, "prerep-unstarted.txt"), []byte("ok\n"), 0o644))
	handle := f.completeAndHandle(t, claimed)
	_, _, err = f.runTool(t, "promote_overlay", "call-prerep-unstarted-prom", map[string]any{"overlay_id": handle})
	testutil.FailErr(t, "promote corrected pre-repair job", err)

	if !fileExists(filepath.Join(f.wtPath, "prerep-unstarted.txt")) {
		t.Errorf("prerep-unstarted.txt did NOT land in worktree %s", f.wtPath)
	}
	if fileExists(filepath.Join(f.repoDir, "prerep-unstarted.txt")) {
		t.Errorf("prerep-unstarted.txt wrongly landed in project folder %s", f.repoDir)
	}
}

func testWorktreeChatBoundAfterFinish(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, false)
	sess2, err := f.app.Sessions.Store.Sessions.Create(t.Context(), wire.CreateSessionRequest{
		Posture:   wire.SessionPostureBuild,
		ProjectID: f.proj.ID,
	}, f.proj.ID)
	testutil.FailErr(t, "create session 2", err)
	f.sess = sess2

	_, eff, err := f.runTool(t, "task", "call-prerep-fin", map[string]any{
		"agent_type": "implementer",
		"name":       "prerep-finished",
		"scope":      map[string]any{"mode": "write"},
		"brief":      worktreeBrief("write prerep-finished.txt"),
	})
	testutil.FailErr(t, "spawn", err)
	claimed := f.claimNextAndBranch(t, eff.Dispatch.WorkerID)
	testutil.FailErr(t, "write prerep-finished.txt", os.WriteFile(filepath.Join(claimed.WorkspaceRoot, "prerep-finished.txt"), []byte("pre-repair\n"), 0o644))
	handle := f.completeAndHandle(t, claimed)

	gm := git.NewManager()
	base, err := gm.Branch(t.Context(), f.repoDir)
	testutil.FailErr(t, "base branch", err)
	wt2Parent, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "eval wt parent", err)
	wt2 := filepath.Join(wt2Parent, "wt-"+sess2.ID)
	branch2 := "session/" + sess2.ID
	testutil.FailErr(t, "AddWorktree", gm.AddWorktree(t.Context(), f.repoDir, wt2, branch2, base))
	testutil.FailErr(t, "PutWorktreeBinding", f.app.Sessions.Store.Sessions.PutWorktreeBinding(t.Context(), store.WorktreeBinding{
		SessionID:    sess2.ID,
		ProjectID:    f.proj.ID,
		RepoID:       "r-test",
		Toplevel:     f.repoDir,
		WorktreePath: wt2,
		Branch:       branch2,
		BaseBranch:   base,
	}))

	_, _, promErr := f.runTool(t, "promote_overlay", "call-prerep-fin-prom", map[string]any{"overlay_id": handle})
	rej := requireWorktreeRejectCode(t, promErr, policycode.OverlayPromoteTargetMismatch)
	if rej.Data["path"] != f.repoDir || rej.Data["requested_path"] != wt2 || rej.Data["project_folder"] != true {
		t.Errorf("refusal = %+v, want the result's folder %s and the chat's %s", rej.Data, f.repoDir, wt2)
	}
	if fileExists(filepath.Join(f.repoDir, "prerep-finished.txt")) {
		t.Errorf("prerep-finished.txt silently landed in project folder %s", f.repoDir)
	}
	if fileExists(filepath.Join(wt2, "prerep-finished.txt")) {
		t.Errorf("prerep-finished.txt unexpectedly landed in %s", wt2)
	}
	kept, ok := f.app.Workers.Tasks.Get(claimed.ID)
	if !ok || kept == nil || kept.MergeStatus != wire.WorkerMergeStatusPending {
		t.Errorf("finished result was not kept pending: ok=%v task=%+v", ok, kept)
	}
	f.requireRoundFolder(t, "prerep-finished", handle, map[string]any{"path": f.repoDir, "requested_path": wt2, "project_folder": true})

	testutil.FailErr(t, "return to the project folder", f.app.Sessions.Store.Sessions.RetireWorktreeBinding(t.Context(), sess2.ID))
	_, _, err = f.runTool(t, "promote_overlay", "call-prerep-fin-back", map[string]any{"overlay_id": handle})
	testutil.FailErr(t, "land after the return", err)
	if !fileExists(filepath.Join(f.repoDir, "prerep-finished.txt")) {
		t.Errorf("the result did not land in its folder %s after the return", f.repoDir)
	}
}

// A result of a worktree that is gone lands once the chat has a worktree again.
func testWorktreeChatResultOutlivesWorktree(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, false)
	sessions := f.app.Sessions.Store.Sessions
	gm := git.NewManager()
	base, err := gm.Branch(t.Context(), f.repoDir)
	testutil.FailErr(t, "base branch", err)
	place := enginepaths.SessionWorktreeDir(enginepaths.SessionWorktreesRootUnder(f.app.Workers.Merge.DataDir), f.repoDir, f.sess.ID)
	testutil.FailErr(t, "worktree parent", os.MkdirAll(filepath.Dir(place), 0o700))
	parent, err := filepath.EvalSymlinks(filepath.Dir(place))
	testutil.FailErr(t, "resolve worktree parent", err)
	place = filepath.Join(parent, filepath.Base(place))
	create := func(branch string) {
		testutil.FailErr(t, "leave the old worktree", sessions.RetireWorktreeBinding(t.Context(), f.sess.ID))
		testutil.FailErr(t, "add worktree", gm.AddWorktree(t.Context(), f.repoDir, place, branch, base))
		testutil.FailErr(t, "bind worktree", sessions.PutWorktreeBinding(t.Context(), store.WorktreeBinding{
			SessionID: f.sess.ID, ProjectID: f.proj.ID, RepoID: "r-test", Toplevel: f.repoDir,
			WorktreePath: place, Branch: branch, BaseBranch: base,
		}))
	}
	create("chat/first")
	_, eff, err := f.runTool(t, "task", "call-outlive", map[string]any{
		"agent_type": "implementer",
		"name":       "outlive-writer",
		"scope":      map[string]any{"mode": "write"},
		"brief":      worktreeBrief("write outlive.txt"),
	})
	testutil.FailErr(t, "spawn", err)
	claimed := f.claimNextAndBranch(t, eff.Dispatch.WorkerID)
	testutil.FailErr(t, "write outlive.txt", os.WriteFile(filepath.Join(claimed.WorkspaceRoot, "outlive.txt"), []byte("kept\n"), 0o644))
	handle := f.completeAndHandle(t, claimed)

	testutil.FailErr(t, "remove the worktree", gm.RemoveWorktree(t.Context(), f.repoDir, place))
	testutil.FailErr(t, "return to the project folder", sessions.RetireWorktreeBinding(t.Context(), f.sess.ID))
	for _, tool := range []string{"preview_overlay", "promote_overlay"} {
		_, _, err := f.runTool(t, tool, "call-outlive-"+tool, map[string]any{"overlay_id": handle})
		rej := requireWorktreeRejectCode(t, err, policycode.OverlayPromoteTargetUnavailable)
		if rej.Data["path"] != place || rej.Data["root_status"] != "missing" || rej.Data["chat_worktree"] != true || rej.Data["requested_path"] != f.repoDir {
			t.Errorf("%s: refusal = %+v, want the missing worktree %s and the chat's folder", tool, rej.Data, place)
		}
	}
	if fileExists(place) || fileExists(filepath.Join(f.repoDir, "outlive.txt")) {
		t.Error("a refused landing wrote files")
	}
	f.requireRoundFolder(t, "outlive-writer", handle, map[string]any{"path": place, "requested_path": f.repoDir, "chat_worktree": true})

	create("chat/second")
	_, _, err = f.runTool(t, "promote_overlay", "call-outlive-again", map[string]any{"overlay_id": handle})
	testutil.FailErr(t, "land in the new worktree", err)
	if !fileExists(filepath.Join(place, "outlive.txt")) || fileExists(filepath.Join(f.repoDir, "outlive.txt")) {
		t.Error("the result did not land in the new worktree alone")
	}
}

func branchPrimaryAndForeign(t *testing.T, branchRoot string) (primarySub, foreignSub string) {
	t.Helper()
	branchRoots, err := workspace.BranchRootRefs(branchRoot)
	testutil.FailErr(t, "BranchRootRefs", err)
	for _, r := range branchRoots {
		if r.IsPrimary {
			primarySub = r.Path
		} else {
			foreignSub = r.Path
		}
	}
	if primarySub == "" || foreignSub == "" {
		t.Fatalf("expected primary and foreign branch subdirs, got %+v", branchRoots)
	}
	return primarySub, foreignSub
}

// requireRoundFolder expects both ways to go on from the worker's first result
// to be refused, naming exactly the given folder facts.
func (f *worktreeChatWorkerFixture) requireRoundFolder(t *testing.T, worker, handle string, want map[string]any) {
	t.Helper()
	_, instructErr := f.instructWorker(t, worker, 1, "call-next-"+worker, "continue")
	_, _, buildErr := f.runTool(t, "task", "call-build-"+worker, map[string]any{
		"agent_type": "implementer",
		"name":       worker + "-child",
		"scope":      map[string]any{"mode": "write", "base_overlay_id": handle},
		"brief":      worktreeBrief("build on the result"),
	})
	for way, err := range map[string]error{"next round": instructErr, "build": buildErr} {
		rej := requireWorktreeRejectCode(t, err, policycode.WorkerLaneWorkspaceMismatch)
		for _, fact := range []string{"path", "requested_path", "project_folder", "chat_worktree"} {
			got := rej.Data[fact]
			if got == "" {
				got = nil
			}
			if got != want[fact] {
				t.Errorf("%s: %s = %v, want %v", way, fact, got, want[fact])
			}
		}
	}
}

func testWorktreeChatFolderAttachedAfterLanding(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, false)
	_, eff, err := f.runTool(t, "task", "call-added", map[string]any{
		"agent_type": "implementer",
		"name":       "added-writer",
		"scope":      map[string]any{"mode": "write"},
		"brief":      worktreeBrief("write added.txt"),
	})
	testutil.FailErr(t, "spawn", err)
	claimed := f.claimNextAndBranch(t, eff.Dispatch.WorkerID)
	testutil.FailErr(t, "write added.txt", os.WriteFile(filepath.Join(claimed.WorkspaceRoot, "added.txt"), []byte("kept\n"), 0o644))
	handle := f.completeAndHandle(t, claimed)

	_, _, err = f.runTool(t, "promote_overlay", "call-added-land", map[string]any{"overlay_id": handle})
	testutil.FailErr(t, "land", err)
	attachPlainForeignRoot(t, f)
	_, _, err = f.runTool(t, "task", "call-added-build", map[string]any{
		"agent_type": "implementer",
		"name":       "added-child",
		"scope":      map[string]any{"mode": "write", "base_overlay_id": handle},
		"brief":      worktreeBrief("build on the landed result"),
	})
	// The refusal is that the result has landed, not that its folders differ.
	requireWorktreeRejectCode(t, err, policycode.OverlayBaseNotPending)
	_, err = f.instructWorker(t, "added-writer", 1, "call-added-continue", "continue")
	testutil.FailErr(t, "continue with another folder attached", err)
}

// A worker that builds on an open result also gets a folder attached since
// that result: the base's change in its own folder, the new folder as it is.
func testWorktreeChatFolderAttachedWhileBaseIsOpen(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, false)
	base := f.spawnBaseResult(t, "open")
	attached := attachPlainForeignRoot(t, f)
	_, eff, err := f.runTool(t, "task", "call-open-build", map[string]any{
		"agent_type": "implementer",
		"name":       "open-child",
		"scope":      map[string]any{"mode": "write", "base_overlay_id": base},
		"brief":      worktreeBrief("build on the open result"),
	})
	testutil.FailErr(t, "build on the open result", err)
	claimed := f.claimNextAndBranch(t, eff.Dispatch.WorkerID)
	primarySub, attachedSub := branchPrimaryAndForeign(t, claimed.WorkspaceRoot)
	for _, path := range []string{filepath.Join(primarySub, "base-only.txt"), filepath.Join(primarySub, "wt-only.txt"), filepath.Join(attachedSub, "foreign-only.txt")} {
		if !fileExists(path) {
			t.Errorf("the worker does not see %s", path)
		}
	}
	if fileExists(filepath.Join(attachedSub, "base-only.txt")) {
		t.Error("the base's change also stands in the folder attached since")
	}
	testutil.FailErr(t, "write in the attached folder", os.WriteFile(filepath.Join(attachedSub, "child.txt"), []byte("from-child\n"), 0o644))
	child := f.completeAndHandle(t, claimed)
	for _, handle := range []string{base, child} {
		_, _, err := f.runTool(t, "promote_overlay", "call-open-land-"+handle, map[string]any{"overlay_id": handle})
		testutil.FailErr(t, "land "+handle, err)
	}
	if !fileExists(filepath.Join(f.wtPath, "base-only.txt")) || !fileExists(filepath.Join(attached, "child.txt")) {
		t.Error("the two results did not land in their folders")
	}
}

func attachPlainForeignRoot(t *testing.T, f *worktreeChatWorkerFixture) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "eval plain foreign dir", err)
	testutil.FailErr(t, "write foreign-only.txt", os.WriteFile(filepath.Join(dir, "foreign-only.txt"), []byte("foreign\n"), 0o644))
	reg := f.app.projects.(*project.SQLRegistry)
	_, err = reg.AttachRoot(t.Context(), f.proj.ID, project.AttachRootParams{Path: dir})
	testutil.FailErr(t, "AttachRoot plain", err)
	proj, err := reg.Get(t.Context(), f.proj.ID)
	testutil.FailErr(t, "reload project", err)
	f.proj = proj
	f.foreignDir = dir
	return dir
}

func testWorktreeChatTwoFolderUntouchedMissingLands(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, false)
	attachPlainForeignRoot(t, f)
	_, eff, err := f.runTool(t, "task", "call-2f-untouched-missing", map[string]any{
		"agent_type": "implementer",
		"name":       "two-folder-primary-only",
		"scope":      map[string]any{"mode": "write"},
		"brief":      worktreeBrief("write only primary"),
	})
	testutil.FailErr(t, "spawn", err)
	claimed := f.claimNextAndBranch(t, eff.Dispatch.WorkerID)
	primarySub, _ := branchPrimaryAndForeign(t, claimed.WorkspaceRoot)
	testutil.FailErr(t, "write primary-only.txt", os.WriteFile(filepath.Join(primarySub, "primary-only.txt"), []byte("ok\n"), 0o644))
	handle := f.completeAndHandle(t, claimed)

	testutil.FailErr(t, "remove untouched foreign folder", os.RemoveAll(f.foreignDir))

	if _, _, promErr := f.runTool(t, "promote_overlay", "call-2f-untouched-prom", map[string]any{"overlay_id": handle}); promErr != nil {
		t.Fatalf("promote_overlay with untouched missing folder failed: %v", promErr)
	}
	if !fileExists(filepath.Join(f.wtPath, "primary-only.txt")) {
		t.Errorf("primary-only.txt did NOT land in worktree %s", f.wtPath)
	}
	if fileExists(f.foreignDir) {
		t.Errorf("promote_overlay recreated untouched missing folder %s", f.foreignDir)
	}
}

func testWorktreeChatTwoFolderTouchedMissingRefuses(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, true)
	_, eff, err := f.runTool(t, "task", "call-2f-touched-missing", map[string]any{
		"agent_type": "implementer",
		"name":       "two-folder-foreign-edit",
		"scope":      map[string]any{"mode": "write"},
		"brief":      worktreeBrief("write foreign"),
	})
	testutil.FailErr(t, "spawn", err)
	claimed := f.claimNextAndBranch(t, eff.Dispatch.WorkerID)
	_, foreignSub := branchPrimaryAndForeign(t, claimed.WorkspaceRoot)
	testutil.FailErr(t, "write foreign-missing.txt", os.WriteFile(filepath.Join(foreignSub, "foreign-missing.txt"), []byte("kept\n"), 0o644))
	handle := f.completeAndHandle(t, claimed)

	testutil.FailErr(t, "remove touched foreign folder", os.RemoveAll(f.foreignDir))

	_, _, promErr := f.runTool(t, "promote_overlay", "call-2f-touched-prom", map[string]any{"overlay_id": handle})
	rej := requireWorktreeRejectCode(t, promErr, policycode.OverlayPromoteTargetUnavailable)
	if rej.Data["root_status"] != "missing" {
		t.Errorf("reject root_status = %v, want missing", rej.Data["root_status"])
	}
	if fileExists(f.foreignDir) {
		t.Errorf("promote_overlay recreated missing foreign folder %s", f.foreignDir)
	}
	kept, ok := f.app.Workers.Tasks.Get(claimed.ID)
	if !ok || kept == nil || kept.MergeStatus != wire.WorkerMergeStatusPending {
		t.Errorf("worker result was not kept pending: ok=%v task=%+v", ok, kept)
	}
}

func testWorktreeChatTwoFolderUntouchedMovedLands(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, false)
	attachPlainForeignRoot(t, f)
	_, eff, err := f.runTool(t, "task", "call-2f-legacy-untouched", map[string]any{
		"agent_type": "implementer",
		"name":       "legacy-two-folder-primary-only",
		"scope":      map[string]any{"mode": "write"},
		"brief":      worktreeBrief("write primary only"),
	})
	testutil.FailErr(t, "spawn", err)
	claimed := f.claimNextAndBranch(t, eff.Dispatch.WorkerID)
	primarySub, _ := branchPrimaryAndForeign(t, claimed.WorkspaceRoot)
	testutil.FailErr(t, "write legacy-primary.txt", os.WriteFile(filepath.Join(primarySub, "legacy-primary.txt"), []byte("ok\n"), 0o644))
	handle := f.completeAndHandle(t, claimed)

	foreign2 := initWorktreeChatRepo(t)
	_, err = f.app.DB.ExecContext(t.Context(), `UPDATE project_roots SET path = ? WHERE project_id = ? AND id = ?`, foreign2, f.proj.ID, f.proj.Roots[1].ID)
	testutil.FailErr(t, "repoint untouched foreign root", err)

	if _, _, promErr := f.runTool(t, "promote_overlay", "call-2f-legacy-untouched-prom", map[string]any{"overlay_id": handle}); promErr != nil {
		t.Fatalf("promote_overlay with an untouched folder moved failed: %v", promErr)
	}
	if !fileExists(filepath.Join(f.wtPath, "legacy-primary.txt")) {
		t.Errorf("legacy-primary.txt did NOT land in worktree %s", f.wtPath)
	}
}

func testWorktreeChatTwoFolderTouchedMovedRefuses(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, true)
	_, eff, err := f.runTool(t, "task", "call-2f-legacy-touched", map[string]any{
		"agent_type": "implementer",
		"name":       "legacy-two-folder-foreign-edit",
		"scope":      map[string]any{"mode": "write"},
		"brief":      worktreeBrief("write foreign"),
	})
	testutil.FailErr(t, "spawn", err)
	claimed := f.claimNextAndBranch(t, eff.Dispatch.WorkerID)
	_, foreignSub := branchPrimaryAndForeign(t, claimed.WorkspaceRoot)
	testutil.FailErr(t, "write legacy-foreign.txt", os.WriteFile(filepath.Join(foreignSub, "legacy-foreign.txt"), []byte("kept\n"), 0o644))
	handle := f.completeAndHandle(t, claimed)

	foreign2 := initWorktreeChatRepo(t)
	_, err = f.app.DB.ExecContext(t.Context(), `UPDATE project_roots SET path = ? WHERE project_id = ? AND id = ?`, foreign2, f.proj.ID, f.proj.Roots[1].ID)
	testutil.FailErr(t, "repoint touched foreign root", err)

	_, _, promErr := f.runTool(t, "promote_overlay", "call-2f-legacy-touched-prom", map[string]any{"overlay_id": handle})
	requireWorktreeRejectCode(t, promErr, policycode.OverlayPromoteTargetMismatch)
	if fileExists(filepath.Join(f.foreignDir, "legacy-foreign.txt")) {
		t.Errorf("legacy-foreign.txt unexpectedly landed in old foreign folder %s", f.foreignDir)
	}
	if fileExists(filepath.Join(foreign2, "legacy-foreign.txt")) {
		t.Errorf("legacy-foreign.txt unexpectedly landed in new foreign folder %s", foreign2)
	}
	kept, ok := f.app.Workers.Tasks.Get(claimed.ID)
	if !ok || kept == nil || kept.MergeStatus != wire.WorkerMergeStatusPending {
		t.Errorf("worker result was not kept pending: ok=%v task=%+v", ok, kept)
	}
}

func testWorktreeChatRound2AfterSwitchToWorktreeB(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, false)
	_, eff1, err := f.runTool(t, "task", "call-switch-r1", map[string]any{
		"agent_type": "implementer",
		"name":       "switch-worker",
		"scope":      map[string]any{"mode": "write"},
		"brief":      worktreeBrief("round 1 in worktree A"),
	})
	testutil.FailErr(t, "spawn r1", err)
	c1 := f.claimNextAndBranch(t, eff1.Dispatch.WorkerID)
	testutil.FailErr(t, "write r1.txt", os.WriteFile(filepath.Join(c1.WorkspaceRoot, "r1.txt"), []byte("round1\n"), 0o644))
	h1 := f.completeAndHandle(t, c1)
	if _, _, promErr := f.runTool(t, "promote_overlay", "call-switch-r1-prom", map[string]any{"overlay_id": h1}); promErr != nil {
		t.Fatalf("promote r1 failed: %v", promErr)
	}

	gm := git.NewManager()
	base, err := gm.Branch(t.Context(), f.repoDir)
	testutil.FailErr(t, "base branch", err)
	wtBParent, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "eval wtB parent", err)
	wtB := filepath.Join(wtBParent, "wt-b-"+f.sess.ID)
	branchB := "session/b-" + f.sess.ID
	testutil.FailErr(t, "AddWorktree B", gm.AddWorktree(t.Context(), f.repoDir, wtB, branchB, base))
	testutil.FailErr(t, "write wt-b-only.txt", os.WriteFile(filepath.Join(wtB, "wt-b-only.txt"), []byte("only-in-B\n"), 0o644))
	testutil.FailErr(t, "PutWorktreeBinding B", f.app.Sessions.Store.Sessions.PutWorktreeBinding(t.Context(), store.WorktreeBinding{
		SessionID:    f.sess.ID,
		ProjectID:    f.proj.ID,
		RepoID:       "r-test",
		Toplevel:     f.repoDir,
		WorktreePath: wtB,
		Branch:       branchB,
		BaseBranch:   base,
	}))

	tctxR2, err := f.app.Sessions.Manager.ToolContext.Build(t.Context(), f.sess, toolprofiles.DefaultToolProfileID, inject.Machine{})
	testutil.FailErr(t, "ToolContext.Build r2", err)
	eff2 := &tools.ToolInvocationOut{}
	tctxR2.Identity.ToolCallID = "call-switch-r2"
	tctxR2.Effects.Out = eff2
	tctxR2.Turn.TurnWorkerRoster = tools.TurnWorkerRoster{Known: true, Rounds: map[string]int64{"switch-worker": 1}}
	_, err = f.app.ToolRegistry.Run(t.Context(), "instruct_worker", map[string]any{
		"worker":       "switch-worker",
		"instructions": "write r2.txt in worktree B",
	}, tctxR2)
	testutil.FailErr(t, "instruct r2 in B", err)
	c2 := f.claimNextAndBranch(t, eff2.Dispatch.WorkerID)
	if !fileExists(filepath.Join(c2.WorkspaceRoot, "wt-b-only.txt")) {
		t.Errorf("round 2 did NOT see wt-b-only.txt from worktree B (root=%s)", c2.WorkspaceRoot)
	}
	if fileExists(filepath.Join(c2.WorkspaceRoot, "wt-only.txt")) {
		t.Errorf("round 2 wrongly reused worktree A's lane (wt-only.txt visible)")
	}
	testutil.FailErr(t, "write r2.txt", os.WriteFile(filepath.Join(c2.WorkspaceRoot, "r2.txt"), []byte("round2\n"), 0o644))
	h2 := f.completeAndHandle(t, c2)
	if _, _, promErr := f.runTool(t, "promote_overlay", "call-switch-r2-prom", map[string]any{"overlay_id": h2}); promErr != nil {
		t.Fatalf("promote r2 failed: %v", promErr)
	}
	if !fileExists(filepath.Join(wtB, "r2.txt")) {
		t.Errorf("r2.txt did NOT land in worktree B %s", wtB)
	}
	if fileExists(filepath.Join(f.wtPath, "r2.txt")) {
		t.Errorf("r2.txt wrongly landed in old worktree A %s", f.wtPath)
	}
}

func testWorktreeChatRound2WithUnlandedWorkAfterSwitchRefuses(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, false)
	_, eff1, err := f.runTool(t, "task", "call-unlanded-r1", map[string]any{
		"agent_type": "implementer",
		"name":       "unlanded-worker",
		"scope":      map[string]any{"mode": "write"},
		"brief":      worktreeBrief("unlanded round 1 in worktree A"),
	})
	testutil.FailErr(t, "spawn r1", err)
	c1 := f.claimNextAndBranch(t, eff1.Dispatch.WorkerID)
	testutil.FailErr(t, "write unlanded.txt", os.WriteFile(filepath.Join(c1.WorkspaceRoot, "unlanded.txt"), []byte("unlanded\n"), 0o644))
	_ = f.completeAndHandle(t, c1)

	gm := git.NewManager()
	base, err := gm.Branch(t.Context(), f.repoDir)
	testutil.FailErr(t, "base branch", err)
	wtBParent, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "eval wtB parent", err)
	wtB := filepath.Join(wtBParent, "wt-b2-"+f.sess.ID)
	branchB := "session/b2-" + f.sess.ID
	testutil.FailErr(t, "AddWorktree B", gm.AddWorktree(t.Context(), f.repoDir, wtB, branchB, base))
	testutil.FailErr(t, "PutWorktreeBinding B", f.app.Sessions.Store.Sessions.PutWorktreeBinding(t.Context(), store.WorktreeBinding{
		SessionID:    f.sess.ID,
		ProjectID:    f.proj.ID,
		RepoID:       "r-test",
		Toplevel:     f.repoDir,
		WorktreePath: wtB,
		Branch:       branchB,
		BaseBranch:   base,
	}))

	tctxR2, err := f.app.Sessions.Manager.ToolContext.Build(t.Context(), f.sess, toolprofiles.DefaultToolProfileID, inject.Machine{})
	testutil.FailErr(t, "ToolContext.Build unlanded r2", err)
	tctxR2.Identity.ToolCallID = "call-unlanded-r2"
	tctxR2.Effects.Out = &tools.ToolInvocationOut{}
	tctxR2.Turn.TurnWorkerRoster = tools.TurnWorkerRoster{Known: true, Rounds: map[string]int64{"unlanded-worker": 1}}
	_, instrErr := f.app.ToolRegistry.Run(t.Context(), "instruct_worker", map[string]any{
		"worker":       "unlanded-worker",
		"instructions": "try round 2 in worktree B",
	}, tctxR2)
	rej := requireWorktreeRejectCode(t, instrErr, policycode.WorkerLaneWorkspaceMismatch)
	if rej.Data["path"] != filepath.Clean(f.wtPath) {
		t.Errorf("reject path = %v, want %q", rej.Data["path"], f.wtPath)
	}
}

func testWorktreeChatStackedOpenParentValidatesParentFolder(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, false)
	attachPlainForeignRoot(t, f)

	_, effParent, err := f.runTool(t, "task", "call-stack-parent", map[string]any{
		"agent_type": "implementer",
		"name":       "stack-parent",
		"scope":      map[string]any{"mode": "write"},
		"brief":      worktreeBrief("write parent file in foreign folder"),
	})
	testutil.FailErr(t, "spawn parent", err)
	cParent := f.claimNextAndBranch(t, effParent.Dispatch.WorkerID)
	_, parentForeign := branchPrimaryAndForeign(t, cParent.WorkspaceRoot)
	testutil.FailErr(t, "write parent-foreign.txt", os.WriteFile(filepath.Join(parentForeign, "parent-foreign.txt"), []byte("parent\n"), 0o644))
	parentHandle := f.completeAndHandle(t, cParent)

	_, effChild, err := f.runTool(t, "task", "call-stack-child", map[string]any{
		"agent_type": "implementer",
		"name":       "stack-child",
		"scope":      map[string]any{"mode": "write", "base_overlay_id": parentHandle},
		"brief":      worktreeBrief("write child file in primary folder"),
	})
	testutil.FailErr(t, "spawn child", err)
	cChild := f.claimNextAndBranch(t, effChild.Dispatch.WorkerID)
	childPrimary, _ := branchPrimaryAndForeign(t, cChild.WorkspaceRoot)
	testutil.FailErr(t, "write child-primary.txt", os.WriteFile(filepath.Join(childPrimary, "child-primary.txt"), []byte("child\n"), 0o644))
	childHandle := f.completeAndHandle(t, cChild)

	testutil.FailErr(t, "remove foreign folder", os.RemoveAll(f.foreignDir))

	_, _, promErr := f.runTool(t, "promote_overlay", "call-stack-child-prom", map[string]any{"overlay_id": childHandle})
	rej := requireWorktreeRejectCode(t, promErr, policycode.OverlayPromoteTargetUnavailable)
	if rej.Data["root_status"] != "missing" {
		t.Errorf("reject root_status = %v, want missing", rej.Data["root_status"])
	}
	if fileExists(f.foreignDir) {
		t.Errorf("promote_overlay recreated missing foreign folder %s", f.foreignDir)
	}
	if fileExists(filepath.Join(f.wtPath, "child-primary.txt")) {
		t.Errorf("child-primary.txt partially landed when parent folder was missing")
	}
	kept, ok := f.app.Workers.Tasks.Get(cChild.ID)
	if !ok || kept == nil || kept.MergeStatus != wire.WorkerMergeStatusPending {
		t.Errorf("child result was not kept pending: ok=%v task=%+v", ok, kept)
	}
}

func (f *worktreeChatWorkerFixture) switchChatToWorktreeB(t *testing.T, tag string) string {
	t.Helper()
	gm := git.NewManager()
	base, err := gm.Branch(t.Context(), f.repoDir)
	testutil.FailErr(t, "base branch", err)
	wtBParent, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "eval wtB parent", err)
	wtB := filepath.Join(wtBParent, "wt-"+tag+"-"+f.sess.ID)
	branchB := "session/" + tag + "-" + f.sess.ID
	testutil.FailErr(t, "AddWorktree B", gm.AddWorktree(t.Context(), f.repoDir, wtB, branchB, base))
	testutil.FailErr(t, "write wt-b-only.txt", os.WriteFile(filepath.Join(wtB, "wt-b-only.txt"), []byte("only-in-B\n"), 0o644))
	testutil.FailErr(t, "PutWorktreeBinding B", f.app.Sessions.Store.Sessions.PutWorktreeBinding(t.Context(), store.WorktreeBinding{
		SessionID:    f.sess.ID,
		ProjectID:    f.proj.ID,
		RepoID:       "r-test",
		Toplevel:     f.repoDir,
		WorktreePath: wtB,
		Branch:       branchB,
		BaseBranch:   base,
	}))
	return wtB
}

func (f *worktreeChatWorkerFixture) instructWorker(t *testing.T, workerName string, seenRound int64, callID, instructions string) (*tools.ToolInvocationOut, error) {
	t.Helper()
	tctx, err := f.app.Sessions.Manager.ToolContext.Build(t.Context(), f.sess, toolprofiles.DefaultToolProfileID, inject.Machine{})
	testutil.FailErr(t, "ToolContext.Build "+callID, err)
	eff := &tools.ToolInvocationOut{}
	tctx.Identity.ToolCallID = callID
	tctx.Effects.Out = eff
	tctx.Turn.TurnWorkerRoster = tools.TurnWorkerRoster{Known: true, Rounds: map[string]int64{workerName: seenRound}}
	_, err = f.app.ToolRegistry.Run(t.Context(), "instruct_worker", map[string]any{
		"worker":       workerName,
		"instructions": instructions,
	}, tctx)
	return eff, err
}

func testWorktreeChatRound3UnlandedThenZeroEditThenSwitchRefuses(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, false)
	_, eff1, err := f.runTool(t, "task", "call-u3-r1", map[string]any{
		"agent_type": "implementer",
		"name":       "u3-worker",
		"scope":      map[string]any{"mode": "write"},
		"brief":      worktreeBrief("round 1 unlanded in A"),
	})
	testutil.FailErr(t, "spawn r1", err)
	c1 := f.claimNextAndBranch(t, eff1.Dispatch.WorkerID)
	testutil.FailErr(t, "write u3.txt", os.WriteFile(filepath.Join(c1.WorkspaceRoot, "u3.txt"), []byte("unlanded\n"), 0o644))
	_ = f.completeAndHandle(t, c1)

	// Round 2 ends without changes while Round 1's changes are still unlanded.
	eff2, err := f.instructWorker(t, "u3-worker", 1, "call-u3-r2", "inspect without edits")
	testutil.FailErr(t, "instruct r2", err)
	c2 := f.claimNextAndBranch(t, eff2.Dispatch.WorkerID)
	_ = f.completeAndHandle(t, c2)

	_ = f.switchChatToWorktreeB(t, "u3")
	_, instrErr := f.instructWorker(t, "u3-worker", 2, "call-u3-r3", "try round 3 in B")
	rej := requireWorktreeRejectCode(t, instrErr, policycode.WorkerLaneWorkspaceMismatch)
	if rej.Data["path"] != filepath.Clean(f.wtPath) {
		t.Errorf("reject path = %v, want %q", rej.Data["path"], f.wtPath)
	}
}

func testWorktreeChatRound3RejectedThenResetZeroEditThenSwitchRunsInB(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, false)
	_, eff1, err := f.runTool(t, "task", "call-rej3-r1", map[string]any{
		"agent_type": "implementer",
		"name":       "rej3-worker",
		"scope":      map[string]any{"mode": "write"},
		"brief":      worktreeBrief("round 1 to be rejected in A"),
	})
	testutil.FailErr(t, "spawn r1", err)
	c1 := f.claimNextAndBranch(t, eff1.Dispatch.WorkerID)
	testutil.FailErr(t, "write rej3.txt", os.WriteFile(filepath.Join(c1.WorkspaceRoot, "rej3.txt"), []byte("rejected\n"), 0o644))
	h1 := f.completeAndHandle(t, c1)
	if _, _, rejErr := f.runTool(t, "reject_overlay", "call-rej3-reject", map[string]any{"overlay_id": h1, "reason": "discard"}); rejErr != nil {
		t.Fatalf("reject_overlay r1 failed: %v", rejErr)
	}

	// Round 2 runs the reset and completes with zero edits.
	eff2, err := f.instructWorker(t, "rej3-worker", 1, "call-rej3-r2", "reset without edits")
	testutil.FailErr(t, "instruct r2", err)
	c2 := f.claimNextAndBranch(t, eff2.Dispatch.WorkerID)
	_ = f.completeAndHandle(t, c2)

	wtB := f.switchChatToWorktreeB(t, "rej3")
	eff3, err := f.instructWorker(t, "rej3-worker", 2, "call-rej3-r3", "write r3.txt in B")
	testutil.FailErr(t, "instruct r3 in B", err)
	c3 := f.claimNextAndBranch(t, eff3.Dispatch.WorkerID)
	if !fileExists(filepath.Join(c3.WorkspaceRoot, "wt-b-only.txt")) {
		t.Errorf("round 3 did NOT see wt-b-only.txt from worktree B (root=%s)", c3.WorkspaceRoot)
	}
	if fileExists(filepath.Join(c3.WorkspaceRoot, "wt-only.txt")) {
		t.Errorf("round 3 wrongly reused worktree A's lane")
	}
	testutil.FailErr(t, "write r3.txt", os.WriteFile(filepath.Join(c3.WorkspaceRoot, "r3.txt"), []byte("round3\n"), 0o644))
	h3 := f.completeAndHandle(t, c3)
	if _, _, promErr := f.runTool(t, "promote_overlay", "call-rej3-r3-prom", map[string]any{"overlay_id": h3}); promErr != nil {
		t.Fatalf("promote r3 failed: %v", promErr)
	}
	if !fileExists(filepath.Join(wtB, "r3.txt")) {
		t.Errorf("r3.txt did NOT land in worktree B %s", wtB)
	}
}

func testWorktreeChatDamagedLaneMetadataRefuses(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, false)
	_, eff1, err := f.runTool(t, "task", "call-dmg-r1", map[string]any{
		"agent_type": "implementer",
		"name":       "dmg-worker",
		"scope":      map[string]any{"mode": "write"},
		"brief":      worktreeBrief("round 1 in A"),
	})
	testutil.FailErr(t, "spawn r1", err)
	c1 := f.claimNextAndBranch(t, eff1.Dispatch.WorkerID)
	testutil.FailErr(t, "write dmg.txt", os.WriteFile(filepath.Join(c1.WorkspaceRoot, "dmg.txt"), []byte("round1\n"), 0o644))
	_ = f.completeAndHandle(t, c1)

	// Corrupt the active lane's recorded metadata so LoadBranchRoots fails.
	metaFile := filepath.Join(enginepaths.MetaDirForBranchRoot(c1.WorkspaceRoot), "state.json")
	testutil.FailErr(t, "corrupt lane state.json", os.WriteFile(metaFile, []byte("{corrupt"), 0o600))

	_, instrErr := f.instructWorker(t, "dmg-worker", 1, "call-dmg-r2", "continue after damaged lane")
	rej := requireWorktreeRejectCode(t, instrErr, policycode.WorkerLaneWorkspaceMismatch)
	if rej.Data["root_status"] != "unavailable" || rej.Data["requested_path"] != f.wtPath {
		t.Errorf("damaged lane refusal = %+v", rej.Data)
	}
}

func (f *worktreeChatWorkerFixture) spawnBaseResult(t *testing.T, tag string) string {
	t.Helper()
	_, effBase, err := f.runTool(t, "task", "call-base-"+tag, map[string]any{
		"agent_type": "implementer",
		"name":       "base-" + tag,
		"scope":      map[string]any{"mode": "write"},
		"brief":      worktreeBrief("create base-only.txt"),
	})
	testutil.FailErr(t, "spawn base", err)
	cBase := f.claimNextAndBranch(t, effBase.Dispatch.WorkerID)
	testutil.FailErr(t, "write base-only.txt", os.WriteFile(filepath.Join(cBase.WorkspaceRoot, "base-only.txt"), []byte("from-base "+tag+"\n"), 0o644))
	return f.completeAndHandle(t, cBase)
}

func testWorktreeChatStackedRound1RejectedKeepsBaseChanges(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, false)
	baseHandle := f.spawnBaseResult(t, "rej")

	_, eff1, err := f.runTool(t, "task", "call-srej-r1", map[string]any{
		"agent_type": "implementer",
		"name":       "stacked-rej",
		"scope":      map[string]any{"mode": "write", "base_overlay_id": baseHandle},
		"brief":      worktreeBrief("round 1 on base"),
	})
	testutil.FailErr(t, "spawn stacked r1", err)
	c1 := f.claimNextAndBranch(t, eff1.Dispatch.WorkerID)
	testutil.FailErr(t, "write child-r1.txt", os.WriteFile(filepath.Join(c1.WorkspaceRoot, "child-r1.txt"), []byte("bad\n"), 0o644))
	h1 := f.completeAndHandle(t, c1)
	if _, _, rejErr := f.runTool(t, "reject_overlay", "call-srej-reject", map[string]any{"overlay_id": h1, "reason": "retry"}); rejErr != nil {
		t.Fatalf("reject_overlay stacked r1 failed: %v", rejErr)
	}

	eff2, err := f.instructWorker(t, "stacked-rej", 1, "call-srej-r2", "retry on top of base")
	testutil.FailErr(t, "instruct stacked r2", err)
	c2 := f.claimNextAndBranch(t, eff2.Dispatch.WorkerID)
	if !fileExists(filepath.Join(c2.WorkspaceRoot, "base-only.txt")) {
		t.Errorf("round 2 after rejection lost base-only.txt (root=%s)", c2.WorkspaceRoot)
	}
	if fileExists(filepath.Join(c2.WorkspaceRoot, "child-r1.txt")) {
		t.Errorf("round 2 after rejection kept rejected child-r1.txt")
	}
}

func testWorktreeChatStackedZeroEditSwitchRefusesUnlandedBase(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, false)
	baseHandle := f.spawnBaseResult(t, "unlanded")

	_, eff1, err := f.runTool(t, "task", "call-sun-r1", map[string]any{
		"agent_type": "implementer",
		"name":       "stacked-unlanded",
		"scope":      map[string]any{"mode": "write", "base_overlay_id": baseHandle},
		"brief":      worktreeBrief("zero-edit round 1 on unlanded base"),
	})
	testutil.FailErr(t, "spawn stacked r1", err)
	c1 := f.claimNextAndBranch(t, eff1.Dispatch.WorkerID)
	_ = f.completeAndHandle(t, c1)

	wtB := f.switchChatToWorktreeB(t, "sun")
	_, instrErr := f.instructWorker(t, "stacked-unlanded", 1, "call-sun-r2", "try round 2 in B")
	rej := requireWorktreeRejectCode(t, instrErr, policycode.WorkerLaneWorkspaceMismatch)
	if rej.Data["base_overlay_id"] != baseHandle || rej.Data["requested_path"] != wtB || rej.Data["root_status"] != "" {
		t.Errorf("unlanded base refusal = %+v", rej.Data)
	}
}

func testWorktreeChatStackedZeroEditSwitchAfterBaseLandedRunsInB(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, false)
	baseHandle := f.spawnBaseResult(t, "landed")

	_, eff1, err := f.runTool(t, "task", "call-slan-r1", map[string]any{
		"agent_type": "implementer",
		"name":       "stacked-landed",
		"scope":      map[string]any{"mode": "write", "base_overlay_id": baseHandle},
		"brief":      worktreeBrief("zero-edit round 1 before base lands"),
	})
	testutil.FailErr(t, "spawn stacked r1", err)
	c1 := f.claimNextAndBranch(t, eff1.Dispatch.WorkerID)
	_ = f.completeAndHandle(t, c1)

	if _, _, promErr := f.runTool(t, "promote_overlay", "call-slan-base-prom", map[string]any{"overlay_id": baseHandle}); promErr != nil {
		t.Fatalf("promote base failed: %v", promErr)
	}

	wtB := f.switchChatToWorktreeB(t, "slan")
	eff2, err := f.instructWorker(t, "stacked-landed", 1, "call-slan-r2", "write in B after base landed")
	testutil.FailErr(t, "instruct stacked r2 in B", err)
	c2 := f.claimNextAndBranch(t, eff2.Dispatch.WorkerID)
	if !fileExists(filepath.Join(c2.WorkspaceRoot, "wt-b-only.txt")) {
		t.Errorf("round 2 did NOT see wt-b-only.txt from worktree B (root=%s)", c2.WorkspaceRoot)
	}
	testutil.FailErr(t, "write stacked-b.txt", os.WriteFile(filepath.Join(c2.WorkspaceRoot, "stacked-b.txt"), []byte("in-B\n"), 0o644))
	h2 := f.completeAndHandle(t, c2)
	if _, _, promErr := f.runTool(t, "promote_overlay", "call-slan-r2-prom", map[string]any{"overlay_id": h2}); promErr != nil {
		t.Fatalf("promote stacked r2 failed: %v", promErr)
	}
	if !fileExists(filepath.Join(wtB, "stacked-b.txt")) {
		t.Errorf("stacked-b.txt did NOT land in worktree B %s", wtB)
	}
}

func (f *worktreeChatWorkerFixture) closeWorkerByName(t *testing.T, name string) {
	t.Helper()
	actor := workerrecords.Actor{SessionID: f.sess.ID, Role: workerrecords.RoleCoordinator, PrincipalID: f.sess.ID}
	w, err := f.app.Workers.Records.Resolve(t.Context(), actor, name)
	testutil.FailErr(t, "resolve "+name, err)
	_, err = f.app.Workers.Records.Close(t.Context(), actor, workerrecords.Op{ID: "close-" + name}, w.ID, "done")
	testutil.FailErr(t, "close "+name, err)
}

func testWorktreeChatStackedBaseLandedAndClosedRuns(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, false)
	baseHandle := f.spawnBaseResult(t, "closed-landed")

	_, eff1, err := f.runTool(t, "task", "call-scl-r1", map[string]any{
		"agent_type": "implementer",
		"name":       "stacked-cl",
		"scope":      map[string]any{"mode": "write", "base_overlay_id": baseHandle},
		"brief":      worktreeBrief("round 1 before base lands and closes"),
	})
	testutil.FailErr(t, "spawn stacked r1", err)
	c1 := f.claimNextAndBranch(t, eff1.Dispatch.WorkerID)
	_ = f.completeAndHandle(t, c1)

	if _, _, promErr := f.runTool(t, "promote_overlay", "call-scl-base-prom", map[string]any{"overlay_id": baseHandle}); promErr != nil {
		t.Fatalf("promote base failed: %v", promErr)
	}
	f.closeWorkerByName(t, "base-closed-landed")

	eff2, err := f.instructWorker(t, "stacked-cl", 1, "call-scl-r2", "continue after base worker closed")
	testutil.FailErr(t, "instruct stacked r2 after base closed", err)
	c2 := f.claimNextAndBranch(t, eff2.Dispatch.WorkerID)
	testutil.FailErr(t, "write after-close.txt", os.WriteFile(filepath.Join(c2.WorkspaceRoot, "after-close.txt"), []byte("ok\n"), 0o644))
	_ = f.completeAndHandle(t, c2)
}

func testWorktreeChatStackedBaseOpenAndClosedKeepsBase(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, false)
	baseHandle := f.spawnBaseResult(t, "closed-open")

	_, eff1, err := f.runTool(t, "task", "call-sco-r1", map[string]any{
		"agent_type": "implementer",
		"name":       "stacked-co",
		"scope":      map[string]any{"mode": "write", "base_overlay_id": baseHandle},
		"brief":      worktreeBrief("round 1 on open base whose worker closes"),
	})
	testutil.FailErr(t, "spawn stacked r1", err)
	c1 := f.claimNextAndBranch(t, eff1.Dispatch.WorkerID)
	testutil.FailErr(t, "write sco-r1.txt", os.WriteFile(filepath.Join(c1.WorkspaceRoot, "sco-r1.txt"), []byte("bad\n"), 0o644))
	h1 := f.completeAndHandle(t, c1)
	if _, _, rejErr := f.runTool(t, "reject_overlay", "call-sco-rej", map[string]any{"overlay_id": h1, "reason": "retry"}); rejErr != nil {
		t.Fatalf("reject_overlay failed: %v", rejErr)
	}
	f.closeWorkerByName(t, "base-closed-open")

	eff2, err := f.instructWorker(t, "stacked-co", 1, "call-sco-r2", "retry after base worker closed")
	testutil.FailErr(t, "instruct stacked r2", err)
	c2 := f.claimNextAndBranch(t, eff2.Dispatch.WorkerID)
	if !fileExists(filepath.Join(c2.WorkspaceRoot, "base-only.txt")) {
		t.Errorf("round 2 after base worker closed lost base-only.txt")
	}
	if fileExists(filepath.Join(c2.WorkspaceRoot, "sco-r1.txt")) {
		t.Errorf("round 2 kept rejected sco-r1.txt")
	}
}

func testWorktreeChatPlannedWorkerWithBaseKeepsBase(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, false)
	baseHandle := f.spawnBaseResult(t, "planned")

	bpContent := "# Stacked plan\n<!-- lycaon:tasks [{\"id\":\"plan-leg-1\",\"title\":\"Planned stacked\",\"agent_type\":\"implementer\",\"scope\":\"write\",\"files\":[\"plan-r1.txt\"]}] -->\n"
	bp, err := f.app.Workflows.Blueprints.Create(t.Context(), f.proj.ID, "stacked plan", "", "", bpContent)
	testutil.FailErr(t, "create blueprint", err)
	_, err = f.app.DB.ExecContext(t.Context(), `
		INSERT INTO blueprint_approvals(project_id, path, content_digest, workflow_revision, status, approved_at, approved_via, approved_by_person_id, session_id)
		VALUES (?, ?, ?, 0, 'approved', ?, 'api', (SELECT id FROM people WHERE role = 'owner'), ?)`,
		f.proj.ID, bp.Path, blueprint.ContentDigest(bp.Content), timelayout.Format(bp.UpdatedAt), f.sess.ID)
	testutil.FailErr(t, "approve blueprint", err)

	actor := workerrecords.Actor{SessionID: f.sess.ID, Role: workerrecords.RoleCoordinator, PrincipalID: f.sess.ID}
	seeded, err := f.app.Workers.Plan.PlanFromBlueprint(t.Context(), workerplan.SeedRequest{
		Actor:         actor,
		OperationID:   "plan-seed-1",
		ProjectID:     f.proj.ID,
		WorkspacePath: f.wtPath,
		BlueprintPath: bp.Path,
	})
	testutil.FailErr(t, "seed planned worker", err)
	plannedName := seeded.Legs[0].Worker

	_, eff1, err := f.runTool(t, "task", "call-plan-r1", map[string]any{
		"agent_type":       "implementer",
		"name":             plannedName,
		"workflow_work_id": "plan-leg-1",
		"scope":            map[string]any{"mode": "write", "base_overlay_id": baseHandle},
		"brief":            worktreeBrief("planned round 1 on base"),
	})
	testutil.FailErr(t, "start planned worker with base", err)
	c1 := f.claimNextAndBranch(t, eff1.Dispatch.WorkerID)
	if !fileExists(filepath.Join(c1.WorkspaceRoot, "base-only.txt")) {
		t.Errorf("planned worker round 1 did not see base-only.txt")
	}
	testutil.FailErr(t, "write plan-r1.txt", os.WriteFile(filepath.Join(c1.WorkspaceRoot, "plan-r1.txt"), []byte("bad\n"), 0o644))
	h1 := f.completeAndHandle(t, c1)
	if _, _, rejErr := f.runTool(t, "reject_overlay", "call-plan-rej", map[string]any{"overlay_id": h1, "reason": "retry"}); rejErr != nil {
		t.Fatalf("reject_overlay planned r1 failed: %v", rejErr)
	}

	eff2, err := f.instructWorker(t, plannedName, 1, "call-plan-r2", "retry planned worker on base")
	testutil.FailErr(t, "instruct planned r2", err)
	c2 := f.claimNextAndBranch(t, eff2.Dispatch.WorkerID)
	if !fileExists(filepath.Join(c2.WorkspaceRoot, "base-only.txt")) {
		t.Errorf("planned worker round 2 lost base-only.txt after rejection")
	}
}

func testWorktreeChatStackedRound2TracksBaseOnReject(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, false)
	baseHandle := f.spawnBaseResult(t, "r2-rej")

	_, eff1, err := f.runTool(t, "task", "call-sr2-r1", map[string]any{
		"agent_type": "implementer",
		"name":       "stacked-r2-rej",
		"scope":      map[string]any{"mode": "write", "base_overlay_id": baseHandle},
		"brief":      worktreeBrief("round 1 changes nothing"),
	})
	testutil.FailErr(t, "spawn stacked r1", err)
	c1 := f.claimNextAndBranch(t, eff1.Dispatch.WorkerID)
	_ = f.completeAndHandle(t, c1)

	eff2, err := f.instructWorker(t, "stacked-r2-rej", 1, "call-sr2-r2", "round 2 changes b2.txt")
	testutil.FailErr(t, "instruct stacked r2", err)
	c2 := f.claimNextAndBranch(t, eff2.Dispatch.WorkerID)
	testutil.FailErr(t, "write b2.txt", os.WriteFile(filepath.Join(c2.WorkspaceRoot, "b2.txt"), []byte("from-b2\n"), 0o644))
	_ = f.completeAndHandle(t, c2)

	// Rejecting base A must also dispose stacked worker B's round 2 (which has no Scope.BaseOverlayID).
	if _, _, rejErr := f.runTool(t, "reject_overlay", "call-sr2-rej-base", map[string]any{"overlay_id": baseHandle, "reason": "drop base"}); rejErr != nil {
		t.Fatalf("reject base failed: %v", rejErr)
	}
	b2Task, ok := f.app.Workers.Tasks.Get(c2.ID)
	if !ok || b2Task == nil {
		t.Fatalf("read b2 task: ok=%v", ok)
	}
	if b2Task.MergeStatus == wire.WorkerMergeStatusPending {
		t.Fatalf("stacked round 2 stayed pending after base rejection: status=%q", b2Task.MergeStatus)
	}
}

func testWorktreeChatStackedRound2TracksBaseOnLandAndClearsOnFreshLane(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, false)
	baseHandle := f.spawnBaseResult(t, "r2-land")

	_, eff1, err := f.runTool(t, "task", "call-sl2-r1", map[string]any{
		"agent_type": "implementer",
		"name":       "stacked-r2-land",
		"scope":      map[string]any{"mode": "write", "base_overlay_id": baseHandle},
		"brief":      worktreeBrief("round 1 changes nothing"),
	})
	testutil.FailErr(t, "spawn stacked r1", err)
	c1 := f.claimNextAndBranch(t, eff1.Dispatch.WorkerID)
	_ = f.completeAndHandle(t, c1)

	eff2, err := f.instructWorker(t, "stacked-r2-land", 1, "call-sl2-r2", "round 2 changes b2-land.txt")
	testutil.FailErr(t, "instruct stacked r2", err)
	c2 := f.claimNextAndBranch(t, eff2.Dispatch.WorkerID)
	testutil.FailErr(t, "write b2-land.txt", os.WriteFile(filepath.Join(c2.WorkspaceRoot, "b2-land.txt"), []byte("from-b2\n"), 0o644))
	h2 := f.completeAndHandle(t, c2)

	// Base A lands; B's round 2 is still linked via worker_dependencies and lands cleanly.
	if _, _, promErr := f.runTool(t, "promote_overlay", "call-sl2-prom-base", map[string]any{"overlay_id": baseHandle}); promErr != nil {
		t.Fatalf("promote base failed: %v", promErr)
	}
	if baseRes := f.baseResultOf(t, c2.ID); baseRes != baseHandle {
		t.Fatalf("base of c2 before fresh lane = %q, want %q", baseRes, baseHandle)
	}
	if _, _, promErr := f.runTool(t, "promote_overlay", "call-sl2-prom-b2", map[string]any{"overlay_id": h2}); promErr != nil {
		t.Fatalf("promote b2 failed: %v", promErr)
	}

	// Next round starts a fresh lane from live trunk after both landed, clearing the old base dependency.
	eff3, err := f.instructWorker(t, "stacked-r2-land", 2, "call-sl2-r3", "round 3 on fresh lane")
	testutil.FailErr(t, "instruct stacked r3", err)
	c3 := f.claimNextAndBranch(t, eff3.Dispatch.WorkerID)
	if baseRes := f.baseResultOf(t, c3.ID); baseRes != "" {
		t.Fatalf("base of c3 after fresh lane = %q, want empty", baseRes)
	}
}

func testWorktreeChatDamagedWorkspaceRootsRefusedAtClaimAndLanding(t *testing.T) {
	cases := []struct {
		name string
		json func(primary string) string
	}{
		{
			name: "two_folders_one_missing_path",
			json: func(primary string) string {
				return `[{"id":"root-primary","label":"repo","path":` + `"` + primary + `"` + `,"is_primary":true},{"id":"root-second","label":"foreign","path":""}]`
			},
		},
		{
			name: "single_empty_object",
			json: func(string) string { return `[{}]` },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name+"_at_claim", func(t *testing.T) {
			f := newWorktreeChatWorkerFixture(t, true)
			_, eff, err := f.runTool(t, "task", "call-dmg-claim-"+tc.name, map[string]any{
				"agent_type": "implementer",
				"name":       "dmg-claim-" + tc.name,
				"scope":      map[string]any{"mode": "write"},
				"brief":      worktreeBrief("damaged roots before claim"),
			})
			testutil.FailErr(t, "spawn", err)
			_, err = f.app.DB.ExecContext(t.Context(), `UPDATE worker_jobs SET workspace_roots_json = ? WHERE id = ?`, tc.json(f.wtPath), eff.Dispatch.WorkerID)
			testutil.FailErr(t, "corrupt workspace_roots_json", err)
			if _, err := f.app.Workers.Queue.Branches.ClaimWorkerBranch(t.Context(), eff.Dispatch.WorkerID); err == nil {
				t.Fatalf("expected ClaimWorkerBranch to refuse damaged workspace_roots_json (%s)", tc.name)
			}
		})

		t.Run(tc.name+"_at_landing", func(t *testing.T) {
			f := newWorktreeChatWorkerFixture(t, true)
			_, eff, err := f.runTool(t, "task", "call-dmg-land-"+tc.name, map[string]any{
				"agent_type": "implementer",
				"name":       "dmg-land-" + tc.name,
				"scope":      map[string]any{"mode": "write"},
				"brief":      worktreeBrief("damaged roots before landing"),
			})
			testutil.FailErr(t, "spawn", err)
			c := f.claimNextAndBranch(t, eff.Dispatch.WorkerID)
			testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(c.WorkspaceRoot, "dmg.txt"), []byte("x\n"), 0o644))
			handle := f.completeAndHandle(t, c)
			_, err = f.app.DB.ExecContext(t.Context(), `UPDATE worker_jobs SET workspace_roots_json = ? WHERE id = ?`, tc.json(f.wtPath), c.ID)
			testutil.FailErr(t, "corrupt workspace_roots_json", err)
			if _, _, promErr := f.runTool(t, "promote_overlay", "call-dmg-prom-"+tc.name, map[string]any{"overlay_id": handle}); promErr == nil {
				t.Fatalf("expected promote_overlay to refuse damaged workspace_roots_json (%s)", tc.name)
			}
		})
	}
}

func testWorktreeChatStackedZeroEditAfterBaseRejectedRecreatesLane(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, false)
	baseHandle := f.spawnBaseResult(t, "rej-zero")

	_, eff1, err := f.runTool(t, "task", "call-zrej-r1", map[string]any{
		"agent_type": "implementer",
		"name":       "stacked-zero-rej",
		"scope":      map[string]any{"mode": "write", "base_overlay_id": baseHandle},
		"brief":      worktreeBrief("round 1 changes nothing"),
	})
	testutil.FailErr(t, "spawn stacked r1", err)
	c1 := f.claimNextAndBranch(t, eff1.Dispatch.WorkerID)
	if !fileExists(filepath.Join(c1.WorkspaceRoot, "base-only.txt")) {
		t.Fatalf("round 1 did not start from base result")
	}
	_ = f.completeAndHandle(t, c1)

	if _, _, rejErr := f.runTool(t, "reject_overlay", "call-zrej-drop-base", map[string]any{"overlay_id": baseHandle, "reason": "drop rejected base"}); rejErr != nil {
		t.Fatalf("reject base failed: %v", rejErr)
	}

	eff2, err := f.instructWorker(t, "stacked-zero-rej", 1, "call-zrej-r2", "round 2 after base rejected")
	testutil.FailErr(t, "instruct stacked r2", err)
	c2 := f.claimNextAndBranch(t, eff2.Dispatch.WorkerID)
	if c2.WorkspaceRoot == c1.WorkspaceRoot {
		t.Fatalf("round 2 reused lane on rejected base (%q) instead of recreating from current source", c2.WorkspaceRoot)
	}
	if fileExists(filepath.Join(c2.WorkspaceRoot, "base-only.txt")) {
		t.Fatalf("round 2 lane still contains rejected base file base-only.txt")
	}
	if baseRes := f.baseResultOf(t, c2.ID); baseRes != "" {
		t.Fatalf("base of c2 = %q, want empty after base dependency dropped", baseRes)
	}
}

func testWorktreeChatCheckpointBelongsToItsFolders(t *testing.T) {
	f := newWorktreeChatWorkerFixture(t, false)
	baseHandle := f.spawnBaseResult(t, "cp-folders")
	gm := git.NewManager()
	baseBranch, err := gm.Branch(t.Context(), f.repoDir)
	testutil.FailErr(t, "base branch", err)

	// Move chat to checkout B (same root ID).
	wtB := f.switchChatToWorktreeB(t, "cp404")

	// 1. Building on checkout A's result while chat is in B is refused at dispatch.
	_, _, buildErr := f.runTool(t, "task", "call-404-build-b", map[string]any{
		"agent_type": "implementer",
		"name":       "child-in-b",
		"scope":      map[string]any{"mode": "write", "base_overlay_id": baseHandle},
		"brief":      worktreeBrief("attempt stacked build in B"),
	})
	rej := requireWorktreeRejectCode(t, buildErr, policycode.WorkerLaneWorkspaceMismatch)
	if gotPath, _ := rej.Data["path"].(string); gotPath != f.wtPath {
		t.Errorf("reject path = %q, want checkout A %q", gotPath, f.wtPath)
	}
	if rej.Data["base_overlay_id"] != baseHandle || rej.Data["requested_path"] != wtB {
		t.Errorf("base in a different folder refusal = %+v", rej.Data)
	}
	if fileExists(filepath.Join(wtB, "base-only.txt")) {
		t.Fatalf("checkout B was modified by refused stacked dispatch")
	}

	// 2. Reviewing checkout A's result while chat is in B runs in A's folders and sees A.
	_, effRev, err := f.runTool(t, "task", "call-404-review-b", map[string]any{
		"agent_type": "repo-researcher",
		"name":       "review-of-a",
		"review_of":  baseHandle,
		"scope":      map[string]any{"mode": "read"},
		"brief":      worktreeBrief("review result from A"),
	})
	testutil.FailErr(t, "dispatch review while in B", err)
	cRev := f.claimNextAndBranch(t, effRev.Dispatch.WorkerID)
	if !fileExists(filepath.Join(cRev.WorkspaceRoot, "base-only.txt")) {
		t.Errorf("reviewer did not see base-only.txt from A (root=%s)", cRev.WorkspaceRoot)
	}
	if fileExists(filepath.Join(cRev.WorkspaceRoot, "wt-b-only.txt")) {
		t.Errorf("reviewer saw wt-b-only.txt from B instead of subject folder A (root=%s)", cRev.WorkspaceRoot)
	}

	// 3. Switching chat back to checkout A lets building on baseHandle succeed and land into A.
	testutil.FailErr(t, "restore binding to A", f.app.Sessions.Store.Sessions.PutWorktreeBinding(t.Context(), store.WorktreeBinding{
		SessionID:    f.sess.ID,
		ProjectID:    f.proj.ID,
		RepoID:       "r-test",
		Toplevel:     f.repoDir,
		WorktreePath: f.wtPath,
		Branch:       "session/" + f.sess.ID,
		BaseBranch:   baseBranch,
	}))
	_, effChild, err := f.runTool(t, "task", "call-404-build-a", map[string]any{
		"agent_type": "implementer",
		"name":       "child-back-in-a",
		"scope":      map[string]any{"mode": "write", "base_overlay_id": baseHandle},
		"brief":      worktreeBrief("build on base back in A"),
	})
	testutil.FailErr(t, "dispatch stacked child back in A", err)
	cChild := f.claimNextAndBranch(t, effChild.Dispatch.WorkerID)
	if !fileExists(filepath.Join(cChild.WorkspaceRoot, "base-only.txt")) {
		t.Errorf("child back in A missing base-only.txt")
	}
	testutil.FailErr(t, "write child-in-a.txt", os.WriteFile(filepath.Join(cChild.WorkspaceRoot, "child-in-a.txt"), []byte("ok\n"), 0o644))
	childHandle := f.completeAndHandle(t, cChild)
	if _, _, promErr := f.runTool(t, "promote_overlay", "call-404-prom-base", map[string]any{"overlay_id": baseHandle}); promErr != nil {
		t.Fatalf("promote base in A failed: %v", promErr)
	}
	if _, _, promErr := f.runTool(t, "promote_overlay", "call-404-prom-child", map[string]any{"overlay_id": childHandle}); promErr != nil {
		t.Fatalf("promote child in A failed: %v", promErr)
	}
	if !fileExists(filepath.Join(f.wtPath, "child-in-a.txt")) || fileExists(filepath.Join(wtB, "child-in-a.txt")) {
		t.Fatalf("child-in-a.txt landed in wrong checkout (A=%v B=%v)", fileExists(filepath.Join(f.wtPath, "child-in-a.txt")), fileExists(filepath.Join(wtB, "child-in-a.txt")))
	}

	// 4. Old job without workspace_roots_json: readable disk branch answers it; missing disk branch is refused as unknown.
	legacyHandle := f.spawnBaseResult(t, "cp-legacy")
	var legacyJobID string
	testutil.FailErr(t, "lookup legacy job", f.app.DB.QueryRowContext(t.Context(), `SELECT worker_job_id FROM worker_results WHERE id = ?`, legacyHandle).Scan(&legacyJobID))
	_, err = f.app.DB.ExecContext(t.Context(), `UPDATE worker_jobs SET workspace_roots_json = '' WHERE id = ?`, legacyJobID)
	testutil.FailErr(t, "clear legacy workspace_roots_json", err)

	// Switch to B: readable disk branch still identifies A and refuses build in B.
	_ = f.switchChatToWorktreeB(t, "cp404-leg")
	_, _, legErrB := f.runTool(t, "task", "call-404-leg-b", map[string]any{
		"agent_type": "implementer",
		"name":       "leg-child-b",
		"scope":      map[string]any{"mode": "write", "base_overlay_id": legacyHandle},
		"brief":      worktreeBrief("legacy base in B"),
	})
	requireWorktreeRejectCode(t, legErrB, policycode.WorkerLaneWorkspaceMismatch)

	// Switch back to A: readable disk branch matches A.
	testutil.FailErr(t, "restore binding to A for legacy", f.app.Sessions.Store.Sessions.PutWorktreeBinding(t.Context(), store.WorktreeBinding{
		SessionID:    f.sess.ID,
		ProjectID:    f.proj.ID,
		RepoID:       "r-test",
		Toplevel:     f.repoDir,
		WorktreePath: f.wtPath,
		Branch:       "session/" + f.sess.ID,
		BaseBranch:   baseBranch,
	}))
	_, _, legErrA := f.runTool(t, "task", "call-404-leg-a", map[string]any{
		"agent_type": "implementer",
		"name":       "leg-child-a",
		"scope":      map[string]any{"mode": "write", "base_overlay_id": legacyHandle},
		"brief":      worktreeBrief("legacy base in A"),
	})
	testutil.FailErr(t, "legacy base with readable disk branch in A", legErrA)

	// Now remove both workspace_relpath and preparation_ref so disk branch cannot be read -> unknown -> refused even in A.
	_, err = f.app.DB.ExecContext(t.Context(), `UPDATE worker_jobs SET workspace_relpath = NULL WHERE id = ?`, legacyJobID)
	testutil.FailErr(t, "clear legacy workspace_relpath", err)
	_, err = f.app.DB.ExecContext(t.Context(), `DELETE FROM worker_workspace_preparations WHERE worker_id = (SELECT worker_id FROM worker_rounds WHERE job_id = ?)`, legacyJobID)
	testutil.FailErr(t, "clear legacy preparations", err)
	_, _, legUnknownErr := f.runTool(t, "task", "call-404-leg-unknown", map[string]any{
		"agent_type": "implementer",
		"name":       "leg-child-unknown",
		"scope":      map[string]any{"mode": "write", "base_overlay_id": legacyHandle},
		"brief":      worktreeBrief("legacy base with unknown folders"),
	})
	rejUnknown := requireWorktreeRejectCode(t, legUnknownErr, policycode.WorkerLaneWorkspaceMismatch)
	if rejUnknown.Data["root_status"] != "unavailable" || rejUnknown.Data["base_overlay_id"] != legacyHandle {
		t.Errorf("unknown folder refusal = %+v", rejUnknown.Data)
	}
}

// baseResultOf names the result that the worker of a job builds on, if any.
func (f *worktreeChatWorkerFixture) baseResultOf(t *testing.T, jobID string) string {
	t.Helper()
	records := f.app.Workers.Records
	actor := workerrecords.Actor{SessionID: f.sess.ID, Role: workerrecords.RoleCoordinator, PrincipalID: f.sess.ID}
	round, ok, err := records.RoundByJob(t.Context(), jobID)
	testutil.FailErr(t, "read the round of "+jobID, err)
	if !ok {
		return ""
	}
	dependencies, err := records.Dependencies(t.Context(), actor, round.WorkerID)
	testutil.FailErr(t, "read the base of "+jobID, err)
	for _, d := range dependencies {
		if d.BaseResultID != "" {
			return d.BaseResultID
		}
	}
	return ""
}
