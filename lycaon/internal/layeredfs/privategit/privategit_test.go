package privategit

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestGitOperationsInAMountedViewLeaveTheProjectUnchanged(t *testing.T) {
	t.Parallel()

	fix := buildRichRepoFixture(t)
	trunkBefore := snapshotDirectoryTreeDigests(t, fix.trunkDir)

	mgr := newTestManager(t, fix.tmpDir)
	viewID := "view-mounted"
	core := newMountedViewWithManager(t, mgr, viewID, fix.trunkDir)
	// Mounted claim must not scan for .git or initialize repositories eagerly.
	met, ok := mgr.RepoMetrics(viewID, ".")
	if ok || met.State != StateUninitialized {
		t.Fatalf("expected uninitialized repo before first access, got %+v (ok=%v)", met, ok)
	}
	if stats := core.Stats(); stats.LowerDirReads != 0 {
		t.Fatalf("expected 0 lower dir reads on mounted claim, got %d", stats.LowerDirReads)
	}

	exec := NewGitExecutor(mgr, viewID)

	// 1. status & diff: verify staged and unstaged source changes are preserved.
	statusOut, err := exec.Run(t.Context(), ".", "status", "--porcelain")
	testutil.FailErr(t, "git status --porcelain", err)
	if !strings.Contains(statusOut, "M  staged.txt") || !strings.Contains(statusOut, " M unstaged.txt") {
		t.Fatalf("expected staged and unstaged distinction preserved, got:\n%s", statusOut)
	}
	unstagedDiff, err := exec.Run(t.Context(), ".", "diff")
	testutil.FailErr(t, "git diff", err)
	if !strings.Contains(unstagedDiff, "+unstaged-user-edit") {
		t.Fatalf("expected unstaged diff, got:\n%s", unstagedDiff)
	}
	stagedDiff, err := exec.Run(t.Context(), ".", "diff", "--cached")
	testutil.FailErr(t, "git diff --cached", err)
	if !strings.Contains(stagedDiff, "+staged-user-edit") {
		t.Fatalf("expected staged diff, got:\n%s", stagedDiff)
	}

	// Verify initialization metrics and that alternates never point to trunk.
	met, ok = mgr.RepoMetrics(viewID, ".")
	if !ok || met.State != StateReady || met.ObjectsImported == 0 || met.BytesImported == 0 {
		t.Fatalf("expected ready InitMetrics with imported objects, got %+v", met)
	}
	altBytes, err := core.ReadFile(layeredfs.QualifiedPath{RootID: "primary", Rel: ".git/objects/info/alternates"})
	testutil.FailErr(t, "read .git/objects/info/alternates via Core", err)
	altStr := strings.TrimSpace(string(altBytes))
	if altStr != mgr.Store().ObjectsDir() || strings.Contains(altStr, fix.trunkDir) {
		t.Fatalf("alternates must point only to retained store %q, got %q", mgr.Store().ObjectsDir(), altStr)
	}

	// Prove index refresh (`git status`) did not manufacture authored file changes in Core!
	logicalChanges, err := core.EnumerateChanges(true)
	testutil.FailErr(t, "EnumerateChanges(true) after status", err)
	if len(logicalChanges) != 0 {
		t.Fatalf("index refresh must not manufacture authored file changes, got %+v", logicalChanges)
	}

	// 2. log & commit (commits the pre-staged change without touching unstaged.txt).
	logBefore, err := exec.Run(t.Context(), ".", "log", "--oneline", "-n", "3")
	testutil.FailErr(t, "git log", err)
	if !strings.Contains(logBefore, "add submodule sub") {
		t.Fatalf("unexpected log output:\n%s", logBefore)
	}
	_, err = exec.Run(t.Context(), ".", "commit", "-m", "worker commits staged file")
	testutil.FailErr(t, "git commit", err)

	// 3. stash push & pop (stashes unstaged.txt and restores it).
	_, err = exec.Run(t.Context(), ".", "stash", "push", "-m", "worker-stash")
	testutil.FailErr(t, "git stash push", err)
	_, err = exec.Run(t.Context(), ".", "stash", "pop")
	testutil.FailErr(t, "git stash pop", err)

	// 4. revert HEAD (reverts the worker commit and updates staged.txt).
	_, err = exec.Run(t.Context(), ".", "revert", "--no-edit", "HEAD")
	testutil.FailErr(t, "git revert HEAD", err)
	folder := copiedWorktree(mgr, viewID)
	revertedBytes, err := os.ReadFile(filepath.Join(folder, "staged.txt"))
	testutil.FailErr(t, "read staged.txt after revert", err)
	if string(revertedBytes) != "staged-base\n" {
		t.Fatalf("expected reverted staged.txt content, got %q", string(revertedBytes))
	}

	// 5. switch & checkout across branches.
	_, err = exec.Run(t.Context(), ".", "switch", "-c", "worker-feature")
	testutil.FailErr(t, "git switch -c worker-feature", err)
	testutil.FailErr(t, "write feature.txt", os.WriteFile(filepath.Join(folder, "feature.txt"), []byte("feature-work\n"), 0o644))
	_, err = exec.Run(t.Context(), ".", "add", "feature.txt")
	testutil.FailErr(t, "git add feature.txt", err)
	_, err = exec.Run(t.Context(), ".", "commit", "-m", "add feature.txt")
	testutil.FailErr(t, "git commit feature.txt", err)
	_, err = exec.Run(t.Context(), ".", "checkout", "main")
	testutil.FailErr(t, "git checkout main", err)
	_, err = exec.Run(t.Context(), ".", "switch", "worker-feature")
	testutil.FailErr(t, "git switch worker-feature", err)

	// 6. worktree list & submodule status + submodule git operations.
	wtList, err := exec.Run(t.Context(), ".", "worktree", "list")
	testutil.FailErr(t, "git worktree list", err)
	if strings.TrimSpace(wtList) == "" {
		t.Fatal("expected non-empty worktree list")
	}
	subStatus, err := exec.Run(t.Context(), ".", "submodule", "status")
	testutil.FailErr(t, "git submodule status", err)
	if !strings.Contains(subStatus, "sub") {
		t.Fatalf("expected sub in submodule status, got %q", subStatus)
	}
	subLog, err := exec.Run(t.Context(), "sub", "log", "--oneline", "-n", "1")
	testutil.FailErr(t, "submodule git log", err)
	if !strings.Contains(subLog, "sub initial commit") {
		t.Fatalf("unexpected submodule log: %q", subLog)
	}

	// 7. Linked worktree initialization & operation.
	wtCore := newMountedViewWithManager(t, mgr, viewID+"-linkedwt", fix.linkedWTDir, fix.trunkDir)
	wtExec := NewGitExecutor(mgr, viewID+"-linkedwt")
	wtStatus, err := wtExec.Run(t.Context(), ".", "status", "--short", "--branch")
	testutil.FailErr(t, "linked worktree git status", err)
	if !strings.Contains(wtStatus, "wt-branch") {
		t.Fatalf("expected linked worktree on wt-branch, got %q", wtStatus)
	}
	wtDotGitAttr, err := wtCore.Stat(layeredfs.QualifiedPath{RootID: "primary", Rel: ".git"})
	testutil.FailErr(t, "stat linked worktree .git", err)
	if wtDotGitAttr.Kind != layeredfs.EntryDirectory {
		t.Fatalf("linked worktree .git must be virtualized as private directory, got %+v", wtDotGitAttr)
	}

	// 8. Prove trunk HEAD, refs, index, config, objects, and working tree are 100% unchanged!
	trunkAfter := snapshotDirectoryTreeDigests(t, fix.trunkDir)
	assertDigestMapsEqual(t, "trunk unchanged after worker operations", trunkBefore, trunkAfter)
}

func TestSecurityConfinementGitlinksConfigAndNativeTools(t *testing.T) {
	t.Parallel()
	fix := buildRichRepoFixture(t)
	mgr := newTestManager(t, fix.tmpDir)

	// 1. Inject malicious config keys into trunk .git/config before worker initialization.
	cfgPath := filepath.Join(fix.trunkDir, ".git", "config")
	origCfg, err := os.ReadFile(cfgPath)
	testutil.FailErr(t, "read trunk config", err)
	maliciousCfg := string(origCfg) + `
[core]
	worktree = /tmp/hijack-worktree
	gitdir = /tmp/hijack-gitdir
	hooksPath = /tmp/hijack-hooks
	fsmonitor = /tmp/hijack-fsmonitor
	sshCommand = /tmp/hijack-ssh
[include]
	path = /tmp/hijack-include
[alias]
	st = !/tmp/hijack-alias
`
	testutil.FailErr(t, "write malicious trunk config", os.WriteFile(cfgPath, []byte(maliciousCfg), 0o644))

	core := newMountedViewWithManager(t, mgr, "view-sec", fix.trunkDir)
	qp := func(rel string) layeredfs.QualifiedPath {
		return layeredfs.QualifiedPath{RootID: "primary", Rel: rel}
	}

	privCfgBytes, err := core.ReadFile(qp(".git/config"))
	testutil.FailErr(t, "read private .git/config", err)
	privCfg := string(privCfgBytes)
	for _, forbidden := range []string{"hijack-worktree", "hijack-gitdir", "hijack-hooks", "hijack-fsmonitor", "hijack-include", "hijack-alias"} {
		if strings.Contains(privCfg, forbidden) {
			t.Fatalf("expected malicious config token %q to be stripped from private config:\n%s", forbidden, privCfg)
		}
	}

	// 2. Native file-tool mutation restriction on .git paths.
	if err := CheckNativeToolPath(".git/config", true); !errors.Is(err, ErrNativeToolGitMutationForbidden) {
		t.Fatalf("expected ErrNativeToolGitMutationForbidden from CheckNativeToolPath, got %v", err)
	}
	if err := CheckNativeToolPath("sub/.git/HEAD", true); !errors.Is(err, ErrNativeToolGitMutationForbidden) {
		t.Fatalf("expected ErrNativeToolGitMutationForbidden on submodule .git, got %v", err)
	}
	testutil.FailErr(t, "SetAccessOrigin OriginNativeTool", SetAccessOrigin(mgr, "view-sec", OriginNativeTool))
	if _, err := core.WriteFile(qp(".git/injected"), []byte("bad"), 0o644); !errors.Is(err, ErrNativeToolGitMutationForbidden) {
		t.Fatalf("expected ErrNativeToolGitMutationForbidden on Core write under OriginNativeTool, got %v", err)
	}
	testutil.FailErr(t, "restore OriginFilesystem", SetAccessOrigin(mgr, "view-sec", OriginFilesystem))

	// 3. Unauthorized external gitlink target and cross-worker gitlink redirection must be rejected.
	badRoot := filepath.Join(fix.tmpDir, "bad-gitlink-repo")
	testutil.FailErr(t, "mkdir bad-gitlink-repo", os.MkdirAll(badRoot, 0o755))
	outsideTarget := filepath.Join(fix.tmpDir, "unauthorized-outside-git")
	testutil.FailErr(t, "mkdir outsideTarget", os.MkdirAll(outsideTarget, 0o755))
	testutil.FailErr(t, "write unauthorized .git file", os.WriteFile(filepath.Join(badRoot, ".git"), []byte("gitdir: "+outsideTarget+"\n"), 0o644))

	badCore := newMountedViewWithManager(t, mgr, "view-bad-gitlink", badRoot)
	_, err = badCore.Stat(qp(".git"))
	if !errors.Is(err, ErrUnauthorizedGitTarget) || !errors.Is(err, layeredfs.ErrPathEscape) {
		t.Fatalf("expected ErrUnauthorizedGitTarget / ErrPathEscape for unauthorized gitlink, got %v", err)
	}

	// Pointing gitlink at another worker's private .git directory must also be refused.
	worker1GitDir, err := readyPrivateGitDir(t.Context(), mgr, "view-sec", ".")
	testutil.FailErr(t, "readyPrivateGitDir view-sec", err)
	testutil.FailErr(t, "write cross-worker .git file", os.WriteFile(filepath.Join(badRoot, ".git"), []byte("gitdir: "+worker1GitDir+"\n"), 0o644))
	if _, err := badCore.Stat(qp(".git")); !errors.Is(err, ErrUnauthorizedGitTarget) {
		t.Fatalf("expected ErrUnauthorizedGitTarget for cross-worker gitlink, got %v", err)
	}

	// 4. Materialized seed limits and context cancellation.
	_, err = mgr.InitializeMaterializedSeed(t.Context(), MaterializedSeedConfig{
		ViewID:    "view-limit-entries",
		TrunkDir:  fix.trunkDir,
		TargetDir: filepath.Join(fix.tmpDir, "limit-entries"),
		Limits:    SeedLimits{MaxEntries: 1},
	})
	if !errors.Is(err, ErrSeedLimitExceeded) {
		t.Fatalf("expected ErrSeedLimitExceeded for MaxEntries=1, got %v", err)
	}

	cancelCtx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = mgr.InitializeMaterializedSeed(cancelCtx, MaterializedSeedConfig{
		ViewID:    "view-canceled",
		TrunkDir:  fix.trunkDir,
		TargetDir: filepath.Join(fix.tmpDir, "canceled-target"),
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on canceled seed, got %v", err)
	}

}

func TestSnapshotMetadataDigestsConcurrentAbsentAndPresentFiles(t *testing.T) {
	t.Parallel()
	repoDir := t.TempDir()
	gittest.Init(t, repoDir)
	testutil.FailErr(t, "write a.txt", os.WriteFile(filepath.Join(repoDir, "a.txt"), []byte("hello\n"), 0o644))
	gittest.CommitAll(t, repoDir, "initial")
	// Remove index and packed-refs so HEAD and refs/ are present while index and packed-refs are absent.
	_ = os.Remove(filepath.Join(repoDir, ".git", "index"))
	_ = os.Remove(filepath.Join(repoDir, ".git", "packed-refs"))

	layout, err := resolveSourceRepoLayout(repoDir, ".", nil, nil)
	testutil.FailErr(t, "resolveSourceRepoLayout", err)

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				digests, hasLock, sErr := snapshotMetadataDigests(t.Context(), layout, requireComplete)
				if sErr != nil || hasLock {
					t.Errorf("snapshotMetadataDigests failed (hasLock=%v): %v", hasLock, sErr)
					return
				}
				if digests["index"] != "absent" || digests["packed-refs"] != "absent" || digests["HEAD"] == "" || digests["HEAD"] == "absent" {
					t.Errorf("unexpected digests: %+v", digests)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestUnifiedCaptureProductionPathMutationLockAndCleanup(t *testing.T) {
	t.Parallel()
	repoDir := t.TempDir()
	gittest.Init(t, repoDir)
	testutil.FailErr(t, "write f.txt", os.WriteFile(filepath.Join(repoDir, "f.txt"), []byte("v1\n"), 0o644))
	gittest.CommitAll(t, repoDir, "c1")

	layout, err := resolveSourceRepoLayout(repoDir, ".", nil, nil)
	testutil.FailErr(t, "resolveSourceRepoLayout", err)

	// 1. Direct tryCaptureSourceMetadataOnce: mutation during hook must return false and clean stageGitDir.
	stage1 := filepath.Join(t.TempDir(), "stage-mutate")
	testutil.FailErr(t, "mkdir stage1", os.MkdirAll(stage1, 0o755))
	origConfig, err := os.ReadFile(filepath.Join(repoDir, ".git", "config"))
	testutil.FailErr(t, "read config", err)
	coherent, err := tryCaptureSourceMetadataOnce(t.Context(), layout, stage1, MountedWorktree, requireComplete, 0, func(wt string, _ int) {
		_ = os.WriteFile(filepath.Join(wt, ".git", "config"), append(origConfig, []byte("\n# mutated\n")...), 0o644)
	})
	testutil.FailErr(t, "restore config", os.WriteFile(filepath.Join(repoDir, ".git", "config"), origConfig, 0o644))
	if err != nil || coherent {
		t.Fatalf("expected coherent=false, err=nil on config mutation during capture, got coherent=%v err=%v", coherent, err)
	}
	if _, statErr := os.Stat(stage1); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("expected failed capture stage1 to be cleaned up, stat err=%v", statErr)
	}

	// 2. Direct tryCaptureSourceMetadataOnce: lock file appearing during hook must return false and clean stageGitDir.
	stage2 := filepath.Join(t.TempDir(), "stage-lock")
	testutil.FailErr(t, "mkdir stage2", os.MkdirAll(stage2, 0o755))
	lockFile := filepath.Join(repoDir, ".git", "refs", "heads", "main.lock")
	coherent, err = tryCaptureSourceMetadataOnce(t.Context(), layout, stage2, MountedWorktree, requireComplete, 0, func(_ string, _ int) {
		_ = os.WriteFile(lockFile, []byte("lock"), 0o644)
	})
	_ = os.Remove(lockFile)
	if err != nil || coherent {
		t.Fatalf("expected coherent=false, err=nil on ref lock during capture, got coherent=%v err=%v", coherent, err)
	}
	if _, statErr := os.Stat(stage2); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("expected failed capture stage2 to be cleaned up, stat err=%v", statErr)
	}

	// 3. Manager capture retry and exhausted-retry staging cleanup.
	backing := filepath.Join(t.TempDir(), "mgr-backing")
	mgr, err := NewManager(ManagerConfig{
		BackingDir:        backing,
		MaxCaptureRetries: 2,
		CaptureAttemptHook: func(wt string, _ int) {
			_ = os.WriteFile(filepath.Join(wt, ".git", "index.lock"), []byte("locked"), 0o644)
		},
	})
	testutil.FailErr(t, "NewManager", err)

	core := newMountedViewWithManager(t, mgr, "view-exhausted", repoDir)
	_, err = core.Stat(layeredfs.QualifiedPath{RootID: "primary", Rel: ".git/HEAD"})
	_ = os.Remove(filepath.Join(repoDir, ".git", "index.lock"))
	if !errors.Is(err, layeredfs.ErrGitPending) {
		t.Fatalf("expected ErrGitPending when capture retries exhausted by index.lock, got %v", err)
	}
	stageBase := filepath.Join(backing, "views", "view-exhausted", "git-staging")
	if entries, rErr := os.ReadDir(stageBase); rErr == nil && len(entries) != 0 {
		t.Fatalf("expected 0 leftover staging directories in %s, got %d", stageBase, len(entries))
	}
}

func TestPrivateGitFallbackDistinguishesNoSourceRepoFromEstablishedAndFailed(t *testing.T) {
	t.Parallel()

	t.Run("genuine_non_repository", func(t *testing.T) {
		t.Parallel()
		fix := buildRichRepoFixture(t)
		mgr := newTestManager(t, fix.tmpDir)
		core := newMountedViewWithManager(t, mgr, "view-nonrepo", fix.trunkDir)

		_, err := core.Mkdir(layeredfs.QualifiedPath{RootID: "primary", Rel: "nested"}, 0o755)
		testutil.FailErr(t, "mkdir nested", err)
		_, err = core.Mkdir(layeredfs.QualifiedPath{RootID: "primary", Rel: "nested/.git"}, 0o755)
		testutil.FailErr(t, "mkdir nested/.git", err)
		_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "nested/.git/HEAD"}, []byte("ref: refs/heads/main\n"), 0o644)
		testutil.FailErr(t, "write nested/.git/HEAD", err)

		view, vErr := getManagedView(mgr, "view-nonrepo")
		testutil.FailErr(t, "getManagedView", vErr)
		rec, ok, rErr := readDurableRepoRecord(mgr, view, "view-nonrepo", "nested")
		if rErr != nil || !ok || rec.Status != repoStatusNoSourceRepo {
			t.Fatalf("expected durable status %q for nested, got rec=%+v ok=%v err=%v", repoStatusNoSourceRepo, rec, ok, rErr)
		}
		if _, gErr := readyPrivateGitDir(t.Context(), mgr, "view-nonrepo", "nested"); !errors.Is(gErr, ErrNoSourceRepository) {
			t.Fatalf("expected ErrNoSourceRepository from readyPrivateGitDir, got %v", gErr)
		}
	})

	t.Run("established_private_history_with_source_git_removed_and_store_failure", func(t *testing.T) {
		t.Parallel()
		srcDir := t.TempDir()
		gittest.Init(t, srcDir)
		testutil.FailErr(t, "write p.txt", os.WriteFile(filepath.Join(srcDir, "p.txt"), []byte("committed\n"), 0o644))
		gittest.CommitAll(t, srcDir, "initial")

		mgr := newTestManager(t, t.TempDir())
		core := newMountedViewWithManager(t, mgr, "view-est", srcDir)
		qp := func(rel string) layeredfs.QualifiedPath {
			return layeredfs.QualifiedPath{RootID: "primary", Rel: rel}
		}

		// Establish private repository.
		_, err := core.ReadFile(qp(".git/HEAD"))
		testutil.FailErr(t, "initial ReadFile(.git/HEAD)", err)
		view, vErr := getManagedView(mgr, "view-est")
		testutil.FailErr(t, "getManagedView", vErr)
		rec, ok, rErr := readDurableRepoRecord(mgr, view, "view-est", ".")
		if rErr != nil || !ok || rec.Status != repoStatusEstablished {
			t.Fatalf("expected durable status %q, got rec=%+v ok=%v err=%v", repoStatusEstablished, rec, ok, rErr)
		}

		// Remove source .git after private repository is established.
		testutil.FailErr(t, "remove source .git", os.RemoveAll(filepath.Join(srcDir, ".git")))

		// Induce a private-store failure by removing the retained store objects directory.
		testutil.FailErr(t, "remove store objectsDir", os.RemoveAll(mgr.Store().ObjectsDir()))

		// Both read and write paths must fail closed with ErrGitPending, never falling back to mutable backing.
		if _, err := core.Stat(qp(".git/HEAD")); !errors.Is(err, layeredfs.ErrGitPending) {
			t.Fatalf("expected ErrGitPending on Stat(.git/HEAD) after store failure, got %v", err)
		}
		if _, err := core.WriteFile(qp(".git/config"), []byte("[core]\n"), 0o644); !errors.Is(err, layeredfs.ErrGitPending) {
			t.Fatalf("expected ErrGitPending on WriteFile(.git/config) after store failure, got %v", err)
		}
		if _, err := core.Mkdir(qp(".git/refs/heads/newdir"), 0o755); !errors.Is(err, layeredfs.ErrGitPending) {
			t.Fatalf("expected ErrGitPending on Mkdir inside .git after store failure, got %v", err)
		}
	})

	t.Run("failed_initialization_with_source_git_removed", func(t *testing.T) {
		t.Parallel()
		srcDir := t.TempDir()
		gittest.Init(t, srcDir)
		testutil.FailErr(t, "write p.txt", os.WriteFile(filepath.Join(srcDir, "p.txt"), []byte("committed\n"), 0o644))
		gittest.CommitAll(t, srcDir, "initial")

		mgr := newTestManager(t, t.TempDir())
		mgr.cfg.FailObjectImportHook = func(_, _ string) error {
			return errors.New("injected import failure")
		}
		core := newMountedViewWithManager(t, mgr, "view-failed-init", srcDir)
		qp := func(rel string) layeredfs.QualifiedPath {
			return layeredfs.QualifiedPath{RootID: "primary", Rel: rel}
		}

		if _, err := core.Stat(qp(".git/HEAD")); !errors.Is(err, layeredfs.ErrGitPending) {
			t.Fatalf("expected initial ErrGitPending, got %v", err)
		}
		// Now remove source .git and clear hook: prior failure must not downgrade to ErrNoSourceRepository.
		testutil.FailErr(t, "remove source .git", os.RemoveAll(filepath.Join(srcDir, ".git")))
		mgr.cfg.FailObjectImportHook = nil

		if _, err := core.Stat(qp(".git/HEAD")); !errors.Is(err, layeredfs.ErrGitPending) {
			t.Fatalf("expected ErrGitPending after source .git removed following failed init, got %v", err)
		}
		if _, err := core.Mkdir(qp(".git"), 0o755); !errors.Is(err, layeredfs.ErrGitPending) {
			t.Fatalf("expected ErrGitPending on Mkdir(.git) after failed init, got %v", err)
		}
	})
}

func TestHasDivergenceDetectsRefAndCommitChanges(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	srcDir := t.TempDir()
	gittest.Init(t, srcDir)
	testutil.FailErr(t, "write p.txt", os.WriteFile(filepath.Join(srcDir, "p.txt"), []byte("committed\n"), 0o644))
	gittest.CommitAll(t, srcDir, "initial")

	mgr := newTestManager(t, t.TempDir())
	core := newMountedViewWithManager(t, mgr, "view-div", srcDir)
	qp := func(rel string) layeredfs.QualifiedPath {
		return layeredfs.QualifiedPath{RootID: "primary", Rel: rel}
	}

	// Uninitialized view has no divergence.
	diverged, err := mgr.RefsChanged(ctx, "view-div", nil)
	testutil.FailErr(t, "uninitialized HasDivergence", err)
	if diverged {
		t.Fatal("uninitialized view reported divergence")
	}

	// Initialize private repo without changing HEAD or refs.
	_, err = core.ReadFile(qp(".git/HEAD"))
	testutil.FailErr(t, "initialize private git", err)
	diverged, err = mgr.RefsChanged(ctx, "view-div", nil)
	testutil.FailErr(t, "clean HasDivergence", err)
	if diverged {
		t.Fatal("clean initialized repo reported divergence")
	}

	// Adding a new branch ref without moving HEAD counts as divergence.
	privGitDir, err := readyPrivateGitDir(t.Context(), mgr, "view-div", ".")
	testutil.FailErr(t, "readyPrivateGitDir", err)
	headOID := strings.TrimSpace(gittest.Run(t, srcDir, "rev-parse", "HEAD"))
	refPath := filepath.Join(privGitDir, "refs", "heads", "extra-branch")
	testutil.FailErr(t, "write branch ref", os.WriteFile(refPath, []byte(headOID+"\n"), 0o644))

	diverged, err = mgr.RefsChanged(ctx, "view-div", nil)
	testutil.FailErr(t, "branch ref HasDivergence", err)
	if !diverged {
		t.Fatal("new branch ref did not report divergence")
	}
}

func TestHasDivergenceMatrixAcrossViewKindsRestartsAndActions(t *testing.T) {
	t.Parallel()
	type actionSpec struct {
		name         string
		wantDiverged bool
		apply        func(t *testing.T, worktree, gitDir string)
	}
	actions := []actionSpec{
		{
			name:         "nothing",
			wantDiverged: false,
			apply:        func(*testing.T, string, string) {},
		},
		{
			name:         "commit",
			wantDiverged: true,
			apply: func(t *testing.T, worktree, gitDir string) {
				gittest.Run(t, worktree, "--git-dir="+gitDir, "--work-tree="+worktree, "commit", "--allow-empty", "-m", "empty commit")
			},
		},
		{
			name:         "branch",
			wantDiverged: true,
			apply: func(t *testing.T, worktree, gitDir string) {
				gittest.Run(t, worktree, "--git-dir="+gitDir, "--work-tree="+worktree, "branch", "side-branch")
			},
		},
		{
			name:         "tag",
			wantDiverged: true,
			apply: func(t *testing.T, worktree, gitDir string) {
				gittest.Run(t, worktree, "--git-dir="+gitDir, "--work-tree="+worktree, "tag", "v0.1-note")
			},
		},
		{
			name:         "stash",
			wantDiverged: true,
			apply: func(t *testing.T, worktree, gitDir string) {
				testutil.FailErr(t, "edit p.txt for stash", os.WriteFile(filepath.Join(worktree, "p.txt"), []byte("stashed\n"), 0o644))
				gittest.Run(t, worktree, "--git-dir="+gitDir, "--work-tree="+worktree, "stash", "push", "-m", "wip")
			},
		},
		{
			name:         "file",
			wantDiverged: false, // File-only edits are tracked by OverlayWorkspaceDivergencePaths, not private git refs.
			apply: func(t *testing.T, worktree, _ string) {
				testutil.FailErr(t, "write untracked file", os.WriteFile(filepath.Join(worktree, "note.txt"), []byte("hi\n"), 0o644))
			},
		},
	}

	for _, kind := range []string{"mounted", "materialized"} {
		for _, restart := range []bool{false, true} {
			for _, act := range actions {
				name := kind + "/" + map[bool]string{false: "no_restart", true: "restart"}[restart] + "/" + act.name
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					ctx := t.Context()
					srcDir := t.TempDir()
					gittest.Init(t, srcDir)
					testutil.FailErr(t, "write p.txt", os.WriteFile(filepath.Join(srcDir, "p.txt"), []byte("committed\n"), 0o644))
					gittest.CommitAll(t, srcDir, "initial")

					backingDir := t.TempDir()
					mgr := newTestManager(t, backingDir)
					viewID := "view-matrix"

					var worktree, gitDir string
					var installed []MaterializedRepoAt
					if kind == "mounted" {
						worktree = t.TempDir()
						testutil.FailErr(t, "copy p.txt", os.WriteFile(filepath.Join(worktree, "p.txt"), []byte("committed\n"), 0o644))
						core := newMountedViewWithManager(t, mgr, viewID, srcDir)
						_, err := core.ReadFile(layeredfs.QualifiedPath{RootID: "primary", Rel: ".git/HEAD"})
						testutil.FailErr(t, "init mounted private git", err)
						gitDir, err = readyPrivateGitDir(t.Context(), mgr, viewID, ".")
						testutil.FailErr(t, "readyPrivateGitDir", err)
					} else {
						worktree = t.TempDir()
						testutil.FailErr(t, "copy p.txt", os.WriteFile(filepath.Join(worktree, "p.txt"), []byte("committed\n"), 0o644))
						seedGitDir := filepath.Join(t.TempDir(), "seed-git")
						testutil.FailErr(t, "copy .git for seed", copyMetadataTree(filepath.Join(srcDir, ".git"), seedGitDir))
						err := mgr.AdoptMaterializedView(ctx, MaterializedViewBinding{
							ViewID: viewID, WorkerID: "w-1", RootID: "primary", TrunkDir: srcDir, WorktreeDir: worktree,
							Repos: []SeededRepo{{RepoRel: ".", PrivateGitDir: seedGitDir}},
						})
						testutil.FailErr(t, "AdoptMaterializedView", err)
						gitDir = filepath.Join(worktree, ".git")
						installed, err = mgr.MaterializedReposOf(viewID)
						testutil.FailErr(t, "read installed repositories", err)
					}

					act.apply(t, worktree, gitDir)

					checkMgr := mgr
					if restart {
						checkMgr = newTestManager(t, backingDir)
						if kind == "mounted" {
							// Register mounted view on restarted manager WITHOUT opening .git yet.
							_ = newMountedViewWithManager(t, checkMgr, viewID, srcDir)
						} else {
							err := checkMgr.AdoptMaterializedView(ctx, MaterializedViewBinding{
								ViewID: viewID, WorkerID: "w-1", RootID: "primary", TrunkDir: srcDir, WorktreeDir: worktree,
								Installed: installed,
							})
							testutil.FailErr(t, "re-adopt materialized view after restart", err)
						}
					}

					got, err := checkMgr.RefsChanged(ctx, viewID, nil)
					testutil.FailErr(t, "HasDivergence", err)
					if got != act.wantDiverged {
						t.Fatalf("HasDivergence(%s) = %v, want %v", name, got, act.wantDiverged)
					}
					if restart && kind == "mounted" {
						// Also verify after opening .git on the restarted mounted view.
						_, err = readyPrivateGitDir(t.Context(), checkMgr, viewID, ".")
						testutil.FailErr(t, "readyPrivateGitDir after restart", err)
						gotAfterOpen, err := checkMgr.RefsChanged(ctx, viewID, nil)
						testutil.FailErr(t, "HasDivergence after open", err)
						if gotAfterOpen != act.wantDiverged {
							t.Fatalf("HasDivergence(%s after open) = %v, want %v", name, gotAfterOpen, act.wantDiverged)
						}
					}
				})
			}
		}
	}
}

func TestHasDivergenceLegacyRecordWithoutInitialRefs(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	srcDir := t.TempDir()
	gittest.Init(t, srcDir)
	testutil.FailErr(t, "write p.txt", os.WriteFile(filepath.Join(srcDir, "p.txt"), []byte("committed\n"), 0o644))
	gittest.CommitAll(t, srcDir, "initial")

	backingDir := t.TempDir()
	mgr := newTestManager(t, backingDir)
	viewID := "view-legacy"
	core := newMountedViewWithManager(t, mgr, viewID, srcDir)
	_, err := core.ReadFile(layeredfs.QualifiedPath{RootID: "primary", Rel: ".git/HEAD"})
	testutil.FailErr(t, "init private git", err)

	// Rewrite durable record without initial_refs to simulate a pre-change record.
	recPath := durableRepoStatePath(mgr, viewID, ".")
	raw, err := os.ReadFile(recPath)
	testutil.FailErr(t, "read durable record", err)
	var doc map[string]any
	testutil.FailErr(t, "unmarshal durable record", json.Unmarshal(raw, &doc))
	delete(doc, "initial_refs")
	trimmed, err := json.Marshal(doc)
	testutil.FailErr(t, "marshal legacy record", err)
	testutil.FailErr(t, "write legacy record", os.WriteFile(recPath, trimmed, 0o644))

	// Restart with legacy record: unchanged round must report false.
	restarted := newTestManager(t, backingDir)
	_ = newMountedViewWithManager(t, restarted, viewID, srcDir)
	got, err := restarted.RefsChanged(ctx, viewID, nil)
	testutil.FailErr(t, "legacy unchanged HasDivergence", err)
	if got {
		t.Fatal("legacy record without initial_refs falsely reported unchanged round as diverged")
	}

	// A commit on the legacy record must still report true.
	gitDir, err := readyPrivateGitDir(t.Context(), restarted, viewID, ".")
	testutil.FailErr(t, "readyPrivateGitDir legacy", err)
	wt := t.TempDir()
	gittest.Run(t, wt, "--git-dir="+gitDir, "--work-tree="+wt, "commit", "--allow-empty", "-m", "legacy commit")
	got, err = restarted.RefsChanged(ctx, viewID, nil)
	testutil.FailErr(t, "legacy commit HasDivergence", err)
	if !got {
		t.Fatal("legacy record failed to detect commit")
	}
}

// After a commit lands on the trunk and a refreshed workspace is opened for
// the next round, a round that changes nothing must report false.
func TestHasDivergenceAfterCommitLandedAndRefreshed(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	srcDir := t.TempDir()
	gittest.Init(t, srcDir)
	testutil.FailErr(t, "write p.txt", os.WriteFile(filepath.Join(srcDir, "p.txt"), []byte("v1\n"), 0o644))
	gittest.CommitAll(t, srcDir, "initial")

	backingDir := t.TempDir()
	mgr := newTestManager(t, backingDir)
	core1 := newMountedViewWithManager(t, mgr, "view-round-1", srcDir)
	_, err := core1.ReadFile(layeredfs.QualifiedPath{RootID: "primary", Rel: ".git/HEAD"})
	testutil.FailErr(t, "init round 1", err)
	gitDir1, err := readyPrivateGitDir(t.Context(), mgr, "view-round-1", ".")
	testutil.FailErr(t, "readyPrivateGitDir round 1", err)
	wt1 := t.TempDir()
	gittest.Run(t, wt1, "--git-dir="+gitDir1, "--work-tree="+wt1, "commit", "--allow-empty", "-m", "round 1 commit")
	got1, err := mgr.RefsChanged(ctx, "view-round-1", nil)
	testutil.FailErr(t, "round 1 HasDivergence", err)
	if !got1 {
		t.Fatal("round 1 commit did not report divergence")
	}

	// Simulate landing onto trunk and refreshing the workspace into a new view.
	gittest.Run(t, srcDir, "commit", "--allow-empty", "-m", "landed round 1 commit")
	testutil.FailErr(t, "release round 1 view", mgr.ReleaseView("view-round-1"))
	core2 := newMountedViewWithManager(t, mgr, "view-round-2", srcDir)
	_, err = core2.ReadFile(layeredfs.QualifiedPath{RootID: "primary", Rel: ".git/HEAD"})
	testutil.FailErr(t, "init refreshed round 2", err)
	got2, err := mgr.RefsChanged(ctx, "view-round-2", nil)
	testutil.FailErr(t, "refreshed round 2 HasDivergence", err)
	if got2 {
		t.Fatal("unchanged round in refreshed workspace after landing falsely reported divergence")
	}
}

// When a stacked child's parent has not landed and the destination
// trunk cannot be read, ExportCheckpointObjects must not fall back to InitialRefs
// (which includes the unlanded parent commit) and omit the parent's commits.
func TestExportCheckpointObjectsIncludesParentCommitsWhenTrunkUnreadable(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	srcDir := t.TempDir()
	gittest.Init(t, srcDir)
	testutil.FailErr(t, "write base.txt", os.WriteFile(filepath.Join(srcDir, "base.txt"), []byte("base\n"), 0o644))
	gittest.CommitAll(t, srcDir, "initial")

	backingDir := t.TempDir()
	mgr := newTestManager(t, backingDir)
	viewID := "view-stacked-child"
	core := newMountedViewWithManager(t, mgr, viewID, srcDir)
	_, err := core.ReadFile(layeredfs.QualifiedPath{RootID: "primary", Rel: ".git/HEAD"})
	testutil.FailErr(t, "init private git", err)

	gitDir, err := readyPrivateGitDir(t.Context(), mgr, viewID, ".")
	testutil.FailErr(t, "readyPrivateGitDir", err)
	wt := t.TempDir()
	// The child inherits a commit that the project has never held.
	gittest.Run(t, wt, "--git-dir="+gitDir, "--work-tree="+wt, "commit", "--allow-empty", "-m", "unlanded parent commit")
	parentOID := strings.TrimSpace(gittest.Run(t, wt, "--git-dir="+gitDir, "rev-parse", "HEAD"))
	parent, err := mgr.CaptureCheckpointGitState(ctx, viewID, "cp-stacked-parent")
	testutil.FailErr(t, "capture parent", err)

	// Child makes its own commit on top of the unlanded parent commit.
	gittest.Run(t, wt, "--git-dir="+gitDir, "--work-tree="+wt, "commit", "--allow-empty", "-m", "child commit")
	childOID := strings.TrimSpace(gittest.Run(t, wt, "--git-dir="+gitDir, "rev-parse", "HEAD"))

	cp, err := mgr.CaptureCheckpointGitState(ctx, viewID, "cp-stacked-child")
	testutil.FailErr(t, "CaptureCheckpointGitState", err)
	cp.InitialRefs = parent.Refs

	tree := strings.TrimSpace(gittest.Run(t, srcDir, "rev-parse", "HEAD^{tree}"))
	checkExport := func(t *testing.T) {
		t.Helper()
		exportDir := t.TempDir()
		testutil.FailErr(t, "ExportCheckpointObjects", mgr.ExportCheckpointObjects(ctx, viewID, cp, exportDir))

		idxMatches, err := filepath.Glob(filepath.Join(exportDir, "pack", "*.idx"))
		testutil.FailErr(t, "glob exported pack idx", err)
		if len(idxMatches) == 0 {
			t.Fatalf("expected exported pack index in %s", filepath.Join(exportDir, "pack"))
		}
		packListing := gittest.Run(t, exportDir, "verify-pack", "-v", idxMatches[0])
		if !strings.Contains(packListing, childOID) {
			t.Fatalf("exported pack missing child commit %s:\n%s", childOID, packListing)
		}
		if !strings.Contains(packListing, parentOID) {
			t.Fatalf("exported pack omitted unlanded parent commit %s:\n%s", parentOID, packListing)
		}
		if !strings.Contains(packListing, tree) {
			t.Fatalf("exported pack omitted missing base tree %s", tree)
		}
	}
	testutil.FailErr(t, "remove reachable tree", os.Remove(filepath.Join(srcDir, ".git", "objects", tree[:2], tree[2:])))
	t.Run("missing tree", checkExport)
	testutil.FailErr(t, "remove trunk .git", os.RemoveAll(filepath.Join(srcDir, ".git")))
	t.Run("unreadable", checkExport)
	gittest.Init(t, srcDir)
	t.Run("empty", checkExport)
	testutil.FailErr(t, "write dangling ref", os.WriteFile(filepath.Join(srcDir, ".git", "refs", "heads", "missing"), []byte(parentOID+"\n"), 0o644))
	t.Run("missing object", checkExport)
}

// A record of a repository that had no refs differs from one that did not say: its first commits may
// be on a branch that HEAD does not name.
func TestRefsChangedSeesTheFirstBranchOfAnEmptyRepository(t *testing.T) {
	ctx := t.Context()
	srcDir, backingDir := t.TempDir(), t.TempDir()
	gittest.Init(t, srcDir)
	const viewID = "view-empty"
	mgr := newTestManager(t, backingDir)
	core := newMountedViewWithManager(t, mgr, viewID, srcDir)
	_, err := core.ReadFile(layeredfs.QualifiedPath{RootID: "primary", Rel: ".git/HEAD"})
	testutil.FailErr(t, "init private git", err)
	gitDir, err := readyPrivateGitDir(ctx, mgr, viewID, ".")
	testutil.FailErr(t, "find private git", err)
	tree := gittest.Run(t, srcDir, "--git-dir="+gitDir, "hash-object", "-w", "-t", "tree", "--stdin")
	commit := strings.TrimSpace(gittest.Run(t, srcDir, "--git-dir="+gitDir, "commit-tree", strings.TrimSpace(tree), "-m", "elsewhere"))
	gittest.Run(t, srcDir, "--git-dir="+gitDir, "update-ref", "refs/heads/elsewhere", commit)

	restarted := newTestManager(t, backingDir)
	_ = newMountedViewWithManager(t, restarted, viewID, srcDir)
	if moved, err := restarted.RefsChanged(ctx, viewID, nil); err != nil || !moved {
		t.Fatalf("a commit on another branch: moved=%t err=%v", moved, err)
	}
}

// Views that cannot be listed may hold repositories that nobody looked at.
func TestRepositoriesMovedReportsViewsItCannotList(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root lists a closed folder")
	}
	backingDir := t.TempDir()
	mgr := newTestManager(t, backingDir)
	views := filepath.Join(backingDir, "views")
	testutil.FailErr(t, "make the views", os.MkdirAll(views, 0o700))
	testutil.FailErr(t, "close the views", os.Chmod(views, 0o300))
	t.Cleanup(func() { _ = os.Chmod(views, 0o700) })
	if _, err := mgr.RepositoriesMoved(t.Context(), "view"); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("views that cannot be listed: %v", err)
	}
}
