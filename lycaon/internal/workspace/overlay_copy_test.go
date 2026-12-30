package workspace_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
)

func TestCreateWorkerWorkspaceCapturesCompleteImmutableSnapshot(t *testing.T) {
	primary := t.TempDir()
	for _, rel := range []string{settingsoverlay.Rel("blueprints/x.md"), "main.go", "pkg/a.go"} {
		p := filepath.Join(primary, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			testutil.FailErr(t, "mkdir", err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			testutil.FailErr(t, "write", err)
		}
	}
	mgr := workspace.NewManager(t.TempDir(), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	binding, err := mgr.CreateWorkerWorkspace(context.Background(), primary, "skip")
	testutil.FailErr(t, "CreateWorkerWorkspace", err)
	defer func() { _ = mgr.DestroyWorkerWorkspace(t.Context(), binding) }()

	if _, err := os.Stat(filepath.Join(binding.Root, "main.go")); err != nil {
		t.Fatalf("claimed snapshot missing main.go: %v", err)
	}
	if _, err := os.Stat(filepath.Join(binding.Root, "pkg", "a.go")); err != nil {
		t.Fatalf("claimed snapshot missing pkg/a.go: %v", err)
	}
	if _, err := os.Stat(filepath.Join(binding.Root, ".git")); !os.IsNotExist(err) {
		t.Fatal("a source with no repository has none in its snapshot")
	}
	meta, err := workspace.LoadJobMeta(enginepaths.MetaDirForBranchRoot(binding.Root))
	testutil.FailErr(t, "LoadJobMeta", err)
	if !meta.SnapshotComplete {
		t.Fatal("claim must mark its immutable snapshot complete")
	}
	if len(meta.Roots) != 1 || meta.Roots[0].Path != filepath.Clean(primary) {
		t.Fatalf("roots=%v", meta.Roots)
	}
}

func TestCreateWorkerWorkspaceRefusesACorruptSourceRepository(t *testing.T) {
	primary := t.TempDir()
	testutil.FailErr(t, "mkdir .git", os.MkdirAll(filepath.Join(primary, ".git"), 0o755))
	testutil.FailErr(t, "write HEAD", os.WriteFile(filepath.Join(primary, ".git", "HEAD"), []byte("x"), 0o644))
	testutil.FailErr(t, "write main.go", os.WriteFile(filepath.Join(primary, "main.go"), []byte("x"), 0o644))
	mgr := workspace.NewManager(t.TempDir(), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	_, err := mgr.CreateWorkerWorkspace(context.Background(), primary, "corrupt")
	if !errors.Is(err, privategit.ErrCorruptObjectStore) {
		t.Fatalf("claim over a corrupt repository = %v, want a typed refusal", err)
	}
}

func TestOverlaySurveyListsCompleteSnapshot(t *testing.T) {
	primary := t.TempDir()
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(primary, "seen.go"), []byte("ok"), 0o644))
	mgr := workspace.NewManager(t.TempDir(), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	binding, err := mgr.CreateWorkerWorkspace(context.Background(), primary, "survey")
	testutil.FailErr(t, "CreateWorkerWorkspace", err)
	defer func() { _ = mgr.DestroyWorkerWorkspace(t.Context(), binding) }()

	entries, err := workspace.OverlaySurveyReadDir(binding.Root, "", sandbox.SurveyOptions{IncludeHidden: true})
	testutil.FailErr(t, "OverlaySurveyReadDir", err)
	names := map[string]bool{}
	for _, e := range entries {
		names[e.DirEntry.Name()] = true
	}
	if !names["seen.go"] {
		t.Fatalf("entries=%v want seen.go", names)
	}
	if body, err := os.ReadFile(filepath.Join(binding.Root, "seen.go")); err != nil || string(body) != "ok" {
		t.Fatalf("snapshot body = %q err=%v", body, err)
	}
	testutil.FailErr(t, "write later canonical file", os.WriteFile(filepath.Join(primary, "later.go"), []byte("later"), 0o644))
	entries, err = workspace.OverlaySurveyReadDir(binding.Root, "", sandbox.SurveyOptions{IncludeHidden: true})
	testutil.FailErr(t, "OverlaySurveyReadDir immutable", err)
	for _, entry := range entries {
		if entry.DirEntry.Name() == "later.go" {
			t.Fatal("complete branch survey leaked a later canonical path")
		}
	}

	testutil.FailErr(t, "mkdir branch-only", os.WriteFile(filepath.Join(binding.Root, "branch_only.go"), []byte("b"), 0o644))
	entries, err = workspace.OverlaySurveyReadDir(binding.Root, "", sandbox.SurveyOptions{IncludeHidden: true})
	testutil.FailErr(t, "OverlaySurveyReadDir2", err)
	names = map[string]bool{}
	for _, e := range entries {
		names[e.DirEntry.Name()] = true
	}
	if !names["branch_only.go"] || !names["seen.go"] {
		t.Fatalf("entries=%v", names)
	}

	testutil.FailErr(t, "remove branch file", os.Remove(filepath.Join(binding.Root, "seen.go")))
	entries, err = workspace.OverlaySurveyReadDir(binding.Root, "", sandbox.SurveyOptions{IncludeHidden: true})
	testutil.FailErr(t, "OverlaySurveyReadDir after removal", err)
	for _, e := range entries {
		if e.DirEntry.Name() == "seen.go" {
			t.Fatal("removed branch file remained in survey")
		}
	}
}

func TestOverlaySurveyWalkRejectsMissingBranch(t *testing.T) {
	err := workspace.OverlaySurveyWalk(context.Background(), filepath.Join(t.TempDir(), "missing"), sandbox.SurveyOptions{},
		func(sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
			return sandbox.SurveyContinue, nil
		})
	if !os.IsNotExist(err) {
		t.Fatalf("OverlaySurveyWalk error = %v", err)
	}
}

func TestOverlaySurveyReadDirRejectsTraversal(t *testing.T) {
	if _, err := workspace.OverlaySurveyReadDir(t.TempDir(), "../outside", sandbox.SurveyOptions{}); err == nil {
		t.Fatal("OverlaySurveyReadDir accepted parent traversal")
	}
}

func TestWorkerSnapshotMirrorsBuildSymlink(t *testing.T) {
	primary := t.TempDir()
	for _, rel := range []string{"main.go", ".build/arm64-apple-macosx/debug/app.o"} {
		p := filepath.Join(primary, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			testutil.FailErr(t, "mkdir", err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			testutil.FailErr(t, "write", err)
		}
	}
	if err := os.Symlink("arm64-apple-macosx/debug", filepath.Join(primary, ".build", "debug")); err != nil {
		testutil.FailErr(t, "symlink .build/debug", err)
	}

	mgr := workspace.NewManager(t.TempDir(), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	binding, err := mgr.CreateWorkerWorkspace(context.Background(), primary, "symlink")
	testutil.FailErr(t, "CreateWorkerWorkspace", err)
	defer func() { _ = mgr.DestroyWorkerWorkspace(t.Context(), binding) }()

	link := filepath.Join(binding.Root, ".build", "debug")
	info, err := os.Lstat(link)
	testutil.FailErr(t, "lstat .build/debug", err)
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf(".build/debug must be mirrored as a symlink, got mode %v", info.Mode())
	}
	target, err := os.Readlink(link)
	testutil.FailErr(t, "readlink .build/debug", err)
	if target != "arm64-apple-macosx/debug" {
		t.Fatalf("link target = %q want arm64-apple-macosx/debug", target)
	}
}

func TestWorkerSnapshotPrunesMetadataNotGitignore(t *testing.T) {
	primary := t.TempDir()
	files := map[string]string{
		".gitignore":     "build-out/\n*.log\n",
		"src/app.go":     "package app",
		"target/big.bin": "artifact",
		"node_modules/x": "dep",
		"build-out/o.js": "compiled",
		"debug.log":      "noise",
		"keep/notes.txt": "keep me",
	}
	for rel, body := range files {
		p := filepath.Join(primary, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			testutil.FailErr(t, "mkdir", err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			testutil.FailErr(t, "write", err)
		}
	}

	mgr := workspace.NewManager(t.TempDir(), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	binding, err := mgr.CreateWorkerWorkspace(context.Background(), primary, "prune")
	testutil.FailErr(t, "CreateWorkerWorkspace", err)
	defer func() { _ = mgr.DestroyWorkerWorkspace(t.Context(), binding) }()

	copied := []string{"src/app.go", "keep/notes.txt", ".gitignore", "build-out/o.js", "debug.log", "target/big.bin", "node_modules/x"}
	for _, rel := range copied {
		if _, err := os.Stat(filepath.Join(binding.Root, filepath.FromSlash(rel))); err != nil {
			testutil.FailErr(t, "expected copied "+rel, err)
		}
	}
	if _, err := os.Stat(filepath.Join(binding.Root, ".git")); !os.IsNotExist(err) {
		t.Fatal(".git must not be copied")
	}
}

func TestProductionCreateWorkerWorkspaceRoutesThroughAdapterAndMountedSelector(t *testing.T) {
	ctx := context.Background()
	primary := t.TempDir()
	testutil.FailErr(t, "mkdir .git", os.MkdirAll(filepath.Join(primary, ".git", "objects", "ab"), 0o755))
	testutil.FailErr(t, "write HEAD", os.WriteFile(filepath.Join(primary, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
	testutil.FailErr(t, "write loose obj", os.WriteFile(filepath.Join(primary, ".git", "objects", "ab", "0123456789abcdef0123456789abcdef012345"), []byte("git-blob"), 0o644))
	testutil.FailErr(t, "write main.go", os.WriteFile(filepath.Join(primary, "main.go"), []byte("package main\n"), 0o644))

	// 1. A small tree is under budget, so the default Manager materializes it and never probes a mount.
	branches := t.TempDir()
	mgr := workspace.NewManager(branches, platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	binding, err := mgr.CreateWorkerWorkspace(ctx, primary, "prod-entry")
	testutil.FailErr(t, "CreateWorkerWorkspace", err)

	if binding.View == nil || binding.Adapter == nil || binding.View.Core == nil {
		t.Fatalf("expected CreateWorkerWorkspace to attach PreparedView and Adapter, got %+v", binding)
	}
	if binding.Selection.Strategy != workspace.ProvisionMaterializedEagerCopy ||
		binding.Selection.Selection.Reason != adapter.SelectionUnderBudget {
		t.Fatalf("expected an under-budget materialized selection, got %+v", binding.Selection)
	}
	if _, ok := binding.View.SeededGitRepos["primary:."]; !ok {
		t.Fatalf("expected private Git initialized in PreparedView.SeededGitRepos, got %+v", binding.View.SeededGitRepos)
	}
	alternates, err := os.ReadFile(filepath.Join(binding.Root, ".git", "objects", "info", "alternates"))
	testutil.FailErr(t, "read private repository alternates", err)
	if strings.Contains(string(alternates), primary) {
		t.Fatalf("private repository borrows source objects: %s", alternates)
	}
	if _, ok := binding.View.Core.CapturedBase(layeredfs.QualifiedPath{RootID: "primary", Rel: "main.go"}); ok {
		t.Fatal("a claim hashed a base it does not need yet")
	}

	// Mutate main.go on disk in binding.Root and verify CheckpointBarrier syncs into binding.View.Core.
	testutil.FailErr(t, "edit main.go", os.WriteFile(filepath.Join(binding.Root, "main.go"), []byte("package main\n// edited\n"), 0o644))
	_, releaseBarrier, err := binding.Adapter.CheckpointBarrier(ctx, binding.View.ViewID)
	testutil.FailErr(t, "CheckpointBarrier", err)
	testutil.FailErr(t, "releaseBarrier", releaseBarrier())
	changes, err := binding.View.Core.EnumerateChanges(true)
	testutil.FailErr(t, "EnumerateChanges", err)
	if len(changes) != 1 || changes[0].Path.Rel != "main.go" || changes[0].Base.SHA256 == "" {
		t.Fatalf("expected main.go synced into Core journal with its pristine base, got %+v", changes)
	}
	if err := mgr.DestroyWorkerWorkspace(t.Context(), binding); !errors.Is(err, workspace.ErrBranchRetained) {
		t.Fatalf("destroy unpublished edit: %v", err)
	}
	edited, err := os.ReadFile(filepath.Join(binding.Root, "main.go"))
	testutil.FailErr(t, "read unpublished edit", err)
	if string(edited) != "package main\n// edited\n" {
		t.Fatalf("unpublished edit changed: %q", edited)
	}

	// 2. A manager built with the mounted selector prepares and releases through the mounted adapter.
	var mountedPrepared, mountedReleased bool
	mountedAdp := adaptertest.NewMounted(adaptertest.MountedConfig{
		AdapterID: adapter.AdapterNFSDarwin,
		TargetOS:  "",
		MountProbeFn: func(ctx context.Context, probeDir, backingDir string) (adapter.ReasonCode, string, error) {
			return adapter.ReasonNone, "", nil
		},
		MountViewFn: func(ctx context.Context, viewID string, roots []adapter.PreparedRoot) error {
			mountedPrepared = true
			return nil
		},
		UnmountViewFn: func(ctx context.Context, viewID, runtimeDir string) error {
			mountedReleased = true
			return nil
		},
	})
	mountedSel := adapter.NewSelector("", mountedAdp, mountedAdp, adapter.NewEagerCopyAdapter())
	mountedSel.BudgetFor = adaptertest.ZeroBudget
	mountedSel.Confinement = fixtureConfinement{}
	mountedMgr := workspace.NewManager(branches, mountedSel, workspace.Filesystem{})
	mBinding, err := mountedMgr.CreateWorkerWorkspace(ctx, primary, "prod-mounted")
	testutil.FailErr(t, "CreateWorkerWorkspace mounted", err)
	if !mountedPrepared || mBinding.View == nil || mBinding.Selection.Facts.PreparationKind != adapter.PreparationMounted {
		t.Fatalf("expected mounted adapter Prepare via CreateWorkerWorkspace, got prepared=%v binding=%+v", mountedPrepared, mBinding)
	}
	testutil.FailErr(t, "DestroyWorkerWorkspace mounted", mountedMgr.DestroyWorkerWorkspace(t.Context(), mBinding))
	if !mountedReleased {
		t.Fatalf("expected DestroyWorkerWorkspace to release mounted view")
	}
}

func TestWorkerSnapshotExcludesLinkedWorktreeAndSubmoduleGitlinks(t *testing.T) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git binary not available")
	}

	backingRepo := t.TempDir()
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command(gitBin, append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, runErr := cmd.CombinedOutput()
		if runErr != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, runErr, out)
		}
	}
	runGit(backingRepo, "init")
	testutil.FailErr(t, "write backing file", os.WriteFile(filepath.Join(backingRepo, "tracked.go"), []byte("package main\n"), 0o644))
	runGit(backingRepo, "add", "tracked.go")
	runGit(backingRepo, "commit", "-m", "initial")

	primary := t.TempDir()
	worktreeDir := filepath.Join(primary, "worktree")
	runGit(backingRepo, "worktree", "add", "-b", "wt-branch", worktreeDir)

	submoduleDir := filepath.Join(primary, "submodule")
	testutil.FailErr(t, "mkdir submodule", os.MkdirAll(submoduleDir, 0o755))
	testutil.FailErr(t, "write submodule .git", os.WriteFile(filepath.Join(submoduleDir, ".git"), []byte("gitdir: "+filepath.Join(backingRepo, ".git")+"\n"), 0o644))
	testutil.FailErr(t, "write submodule file", os.WriteFile(filepath.Join(submoduleDir, "sub.go"), []byte("package sub\n"), 0o644))

	// Human listings on the source root still show both .git gitlink files.
	for _, relDir := range []string{"worktree", "submodule"} {
		entries, readErr := sandbox.SurveyReadDir(filepath.Join(primary, relDir), relDir, sandbox.HumanFilesSurveyOptions())
		testutil.FailErr(t, "human SurveyReadDir "+relDir, readErr)
		found := false
		for _, e := range entries {
			if e.Rel == relDir+"/.git" {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("human listing for %s omitted .git: %+v", relDir, entries)
		}
	}

	mgr := workspace.NewManager(t.TempDir(), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	binding, err := mgr.CreateWorkerWorkspace(context.Background(), primary, "gitlink-isolation")
	testutil.FailErr(t, "CreateWorkerWorkspace", err)
	defer func() { _ = mgr.DestroyWorkerWorkspace(t.Context(), binding) }()

	// Working tree files are copied into the worker branch.
	if _, err := os.Stat(filepath.Join(binding.Root, "worktree", "tracked.go")); err != nil {
		testutil.FailErr(t, "stat copied worktree/tracked.go", err)
	}
	if _, err := os.Stat(filepath.Join(binding.Root, "submodule", "sub.go")); err != nil {
		testutil.FailErr(t, "stat copied submodule/sub.go", err)
	}

	// No gitdir: files exist anywhere in the worker branch.
	testutil.FailErr(t, "walk worker branch", filepath.WalkDir(binding.Root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if strings.HasPrefix(strings.TrimSpace(string(raw)), "gitdir:") {
			t.Fatalf("worker branch retained gitlink file %s", path)
		}
		return nil
	}))

	// The linked worktree proves its linkage and gets a private repository, never the backing one; the
	// submodule's gitlink leaves the granted roots and gets none.
	gitIn := func(dir string, args ...string) (string, error) {
		cmd := exec.Command(gitBin, append([]string{"-C", filepath.Join(binding.Root, dir)}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CEILING_DIRECTORIES="+binding.Root)
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	gitDir, err := gitIn("worktree", "rev-parse", "--absolute-git-dir")
	testutil.FailErr(t, "linked worktree repository", err)
	backingResolved, err := filepath.EvalSymlinks(backingRepo)
	testutil.FailErr(t, "resolve backing repo", err)
	if resolved, rErr := filepath.EvalSymlinks(gitDir); rErr != nil || strings.HasPrefix(resolved, backingResolved) {
		t.Fatalf("the linked worktree reached the backing repository: %s (%v)", gitDir, rErr)
	}
	if out, err := gitIn("submodule", "status"); err == nil {
		t.Fatalf("the external gitlink got a repository:\n%s", out)
	}

	// OverlaySurveyReadDir also skips gitlink .git files if one is present on disk.
	testutil.FailErr(t, "plant branch gitlink", os.WriteFile(filepath.Join(binding.Root, "submodule", ".git"), []byte("gitdir: "+filepath.Join(backingRepo, ".git")+"\n"), 0o644))
	overlayEntries, err := workspace.OverlaySurveyReadDir(binding.Root, "submodule", sandbox.SurveyOptions{IncludeHidden: true})
	testutil.FailErr(t, "OverlaySurveyReadDir submodule", err)
	for _, e := range overlayEntries {
		if e.Rel == "submodule/.git" {
			t.Fatalf("OverlaySurveyReadDir must omit gitlink .git file: %+v", overlayEntries)
		}
	}
}
