package privategit

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func newReattachedMaterializedHostileRepo(t *testing.T) (*hostileRepo, string) {
	t.Helper()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve", err)
	trunk := filepath.Join(tmp, "trunk")
	secret := filepath.Join(tmp, "secret")
	for dir, content := range map[string]string{trunk: "trunk\n", secret: "secret\n"} {
		testutil.FailErr(t, "mkdir", os.MkdirAll(dir, 0o755))
		testutil.FailErr(t, "write", os.WriteFile(filepath.Join(dir, "file"), []byte(content), 0o644))
		gittest.InitCommit(t, dir, "initial")
	}
	secretHead := strings.TrimSpace(gittest.Run(t, secret, "rev-parse", "HEAD"))
	branchRoot := filepath.Join(tmp, "branch")
	worktree := filepath.Join(branchRoot, "work")
	seedMgr := newTestManager(t, filepath.Join(tmp, "seed-backing"))
	_, err = seedMgr.InitializeMaterializedSeed(t.Context(), MaterializedSeedConfig{
		ViewID:    "view-reattach",
		WorkerID:  "worker-reattach",
		TrunkDir:  trunk,
		TargetDir: worktree,
	})
	testutil.FailErr(t, "seed materialized", err)
	repos, err := seedMgr.MaterializedReposOf("view-reattach")
	testutil.FailErr(t, "list repos", err)
	testutil.FailErr(t, "release seed", seedMgr.ReleaseView("view-reattach"))

	// Reattach in a fresh manager (simulating restart/recovery).
	mgr := newTestManager(t, filepath.Join(tmp, "host-backing"))
	gitDir := filepath.Join(worktree, ".git")
	testutil.FailErr(t, "reattach", mgr.ReattachInstalledRepo(
		t.Context(), branchRoot, gitDir, repos[0], seedMgr.store.ObjectsDir(),
	))
	testutil.FailErr(t, "adopt", mgr.AdoptMaterializedView(t.Context(), MaterializedViewBinding{
		ViewID:      "view-reattach",
		WorkerID:    "worker-reattach",
		BranchDir:   branchRoot,
		TrunkDir:    trunk,
		WorktreeDir: worktree,
		Installed:   repos,
	}))
	t.Cleanup(func() { _ = mgr.ReleaseView("view-reattach") })

	// Create a second commit as the worker does so rev-list --count HEAD == 2.
	gittest.Run(t, worktree, "commit", "--allow-empty", "-m", "worker's own")
	head := strings.TrimSpace(gittest.Run(t, worktree, "rev-parse", "HEAD"))

	h := &hostileRepo{
		t:          t,
		mgr:        mgr,
		viewID:     "view-reattach",
		trunk:      trunk,
		git:        gitDir,
		head:       head,
		secret:     secret,
		secretHead: secretHead,
		marker:     filepath.Join(tmp, "ran"),
	}
	return h, worktree
}

func TestGitExecutorIgnoresWorkerAlternatesAfterReattach(t *testing.T) {
	h, _ := newReattachedMaterializedHostileRepo(t)
	h.write("objects/info/alternates", h.mgr.store.ObjectsDir()+"\n"+filepath.Join(h.secret, ".git", "objects")+"\n")

	exec := NewGitExecutor(h.mgr, h.viewID)
	if out, err := exec.Run(t.Context(), ".", "cat-file", "-p", h.secretHead); err == nil {
		t.Fatalf("GitExecutor obeyed worker-edited alternates and read outside commit %s:\n%s", h.secretHead, out)
	}
	if out, err := exec.Run(t.Context(), ".", "rev-parse", "HEAD"); err != nil || strings.TrimSpace(out) != h.head {
		t.Fatalf("GitExecutor rev-parse HEAD = %q, %v (want %s)", strings.TrimSpace(out), err, h.head)
	}
	if _, err := exec.Run(t.Context(), ".", "update-ref", "refs/heads/host-ref", h.head); err != nil {
		t.Fatalf("GitExecutor update-ref failed: %v", err)
	}
	if out, err := exec.Run(t.Context(), ".", "rev-parse", "refs/heads/host-ref"); err != nil || strings.TrimSpace(out) != h.head {
		t.Fatalf("GitExecutor rev-parse host-ref = %q, %v (want %s)", strings.TrimSpace(out), err, h.head)
	}
}

func TestGitExecutorIgnoresWorkerControlFiles(t *testing.T) {
	for _, mode := range []string{"mounted", "materialized"} {
		t.Run(mode, func(t *testing.T) {
			setup := func(t *testing.T) (*hostileRepo, string) {
				t.Helper()
				if mode == "materialized" {
					return newReattachedMaterializedHostileRepo(t)
				}
				h := newHostileRepo(t)
				view, err := getManagedView(h.mgr, h.viewID)
				testutil.FailErr(t, "find view", err)
				return h, view.worktreeDir
			}

			t.Run("objects_info_alternates", func(t *testing.T) {
				h, _ := setup(t)
				h.write("objects/info/alternates", h.mgr.store.ObjectsDir()+"\n"+filepath.Join(h.secret, ".git", "objects")+"\n")
				exec := NewGitExecutor(h.mgr, h.viewID)
				if out, err := exec.Run(t.Context(), ".", "cat-file", "-p", h.secretHead); err == nil {
					t.Fatalf("GitExecutor obeyed objects/info/alternates:\n%s", out)
				}
			})

			t.Run("commondir", func(t *testing.T) {
				h, _ := setup(t)
				h.write("commondir", filepath.Join(h.secret, ".git")+"\n")
				exec := NewGitExecutor(h.mgr, h.viewID)
				if out, err := exec.Run(t.Context(), ".", "cat-file", "-p", h.secretHead); err == nil {
					t.Fatalf("GitExecutor obeyed commondir:\n%s", out)
				}
			})

			t.Run("config_filter_clean", func(t *testing.T) {
				h, wt := setup(t)
				h.write("config", "[core]\n\trepositoryformatversion = 0\n\tbare = false\n[filter \"evil\"]\n\tclean = echo ran >> "+h.marker+"\n\trequired = true\n")
				h.write("info/attributes", "* filter=evil\n")
				testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(wt, "trigger.txt"), []byte("trigger\n"), 0o644))
				exec := NewGitExecutor(h.mgr, h.viewID)
				_, _ = exec.Run(t.Context(), ".", "add", "trigger.txt")
				if _, err := os.Lstat(h.marker); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("GitExecutor ran filter.evil.clean from worker config")
				}
			})

			t.Run("config_include_path", func(t *testing.T) {
				h, wt := setup(t)
				inc := filepath.Join(filepath.Dir(h.marker), "included.gitconfig")
				testutil.FailErr(t, "write include", os.WriteFile(inc, []byte("[filter \"evil\"]\n\tclean = echo ran >> "+h.marker+"\n\trequired = true\n"), 0o644))
				h.write("config", "[core]\n\trepositoryformatversion = 0\n\tbare = false\n[include]\n\tpath = "+inc+"\n")
				h.write("info/attributes", "* filter=evil\n")
				testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(wt, "trigger.txt"), []byte("trigger\n"), 0o644))
				exec := NewGitExecutor(h.mgr, h.viewID)
				_, _ = exec.Run(t.Context(), ".", "add", "trigger.txt")
				if _, err := os.Lstat(h.marker); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("GitExecutor ran included filter.evil.clean from worker include.path")
				}
			})

			t.Run("config_diff_external", func(t *testing.T) {
				h, wt := setup(t)
				h.write("config", "[core]\n\trepositoryformatversion = 0\n\tbare = false\n[diff]\n\texternal = sh -c 'echo ran >> "+h.marker+"'\n")
				testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(wt, "file"), []byte("changed\n"), 0o644))
				exec := NewGitExecutor(h.mgr, h.viewID)
				_, _ = exec.Run(t.Context(), ".", "diff")
				if _, err := os.Lstat(h.marker); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("GitExecutor ran diff.external from worker config")
				}
			})

			t.Run("config_core_worktree", func(t *testing.T) {
				h, _ := setup(t)
				testutil.FailErr(t, "secret untracked", os.WriteFile(filepath.Join(h.secret, "secret_only_file.txt"), []byte("secret\n"), 0o644))
				h.write("config", "[core]\n\trepositoryformatversion = 0\n\tbare = false\n\tworktree = "+h.secret+"\n")
				exec := NewGitExecutor(h.mgr, h.viewID)
				out, err := exec.Run(t.Context(), ".", "status", "--porcelain")
				testutil.FailErr(t, "status", err)
				if strings.Contains(out, "secret_only_file.txt") {
					t.Fatalf("GitExecutor obeyed core.worktree and listed outside directory:\n%s", out)
				}
			})

			t.Run("hooks", func(t *testing.T) {
				h, _ := setup(t)
				for _, hook := range []string{"pre-commit", "post-commit", "reference-transaction"} {
					h.write("hooks/"+hook, "#!/bin/sh\necho ran >> "+h.marker+"\n")
				}
				exec := NewGitExecutor(h.mgr, h.viewID)
				_, err := exec.Run(t.Context(), ".", "update-ref", "refs/heads/check-hooks", h.head)
				testutil.FailErr(t, "update-ref", err)
				if _, err := os.Lstat(h.marker); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("GitExecutor ran worker hook")
				}
			})

			t.Run("info_grafts", func(t *testing.T) {
				h, _ := setup(t)
				h.write("info/grafts", h.head+"\n")
				exec := NewGitExecutor(h.mgr, h.viewID)
				out, err := exec.Run(t.Context(), ".", "rev-list", "--count", "HEAD")
				testutil.FailErr(t, "rev-list", err)
				if strings.TrimSpace(out) != "2" {
					t.Fatalf("GitExecutor obeyed info/grafts: rev-list --count HEAD = %q, want 2", strings.TrimSpace(out))
				}
			})

			t.Run("refs_replace", func(t *testing.T) {
				h, _ := setup(t)
				fake := h.commit("replaced fake commit")
				h.write("refs/replace/"+h.head, fake+"\n")
				exec := NewGitExecutor(h.mgr, h.viewID)
				out, err := exec.Run(t.Context(), ".", "cat-file", "-p", h.head)
				testutil.FailErr(t, "cat-file HEAD", err)
				if !strings.Contains(out, "worker's own") || strings.Contains(out, "replaced fake commit") {
					t.Fatalf("GitExecutor obeyed refs/replace: got %q", out)
				}
			})

			if mode == "materialized" {
				t.Run("gitfile_redirect", func(t *testing.T) {
					h, wt := setup(t)
					testutil.FailErr(t, "remove .git", os.RemoveAll(filepath.Join(wt, ".git")))
					testutil.FailErr(t, "write gitfile", os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: "+filepath.Join(h.secret, ".git")+"\n"), 0o644))
					exec := NewGitExecutor(h.mgr, h.viewID)
					if out, err := exec.Run(t.Context(), ".", "cat-file", "-p", h.secretHead); err == nil {
						t.Fatalf("GitExecutor followed worker .git gitfile:\n%s", out)
					}
				})
			}
		})
	}
}

func TestGitExecutorPreservesShallowCloneAndWorkerGit(t *testing.T) {
	h, wt := newReattachedMaterializedHostileRepo(t)

	// 1. Worker's own legitimate shallow clone inside its worktree works.
	nestedShallow := filepath.Join(wt, "nested-shallow")
	gittest.Run(t, wt, "clone", "--depth=1", "file://"+h.trunk, nestedShallow)
	if _, err := os.Stat(filepath.Join(nestedShallow, ".git", "shallow")); err != nil {
		t.Fatalf("expected shallow file in worker clone: %v", err)
	}
	testutil.FailErr(t, "edit shallow", os.WriteFile(filepath.Join(nestedShallow, "file"), []byte("shallow edit\n"), 0o644))
	gittest.Run(t, nestedShallow, "add", "file")
	gittest.Run(t, nestedShallow, "commit", "-m", "worker shallow commit")
	if got := strings.TrimSpace(gittest.Run(t, nestedShallow, "rev-list", "--count", "HEAD")); got != "2" {
		t.Fatalf("worker shallow clone rev-list --count HEAD = %q, want 2", got)
	}

	// 2. Host GitExecutor respects .git/shallow (DisableGrafts only neutralizes info/grafts).
	h.write("shallow", h.head+"\n")
	exec := NewGitExecutor(h.mgr, h.viewID)
	countOut, err := exec.Run(t.Context(), ".", "rev-list", "--count", "HEAD")
	testutil.FailErr(t, "host rev-list shallow", err)
	if strings.TrimSpace(countOut) != "1" {
		t.Fatalf("shallow rev-list --count HEAD = %q, want 1", strings.TrimSpace(countOut))
	}

	// 3. Worker's own legitimate Git use in the reattached worktree continues to work.
	testutil.FailErr(t, "worker edit", os.WriteFile(filepath.Join(wt, "file"), []byte("worker edit\n"), 0o644))
	gittest.Run(t, wt, "add", "file")
	gittest.Run(t, wt, "commit", "-m", "worker own commit")
	countAfter, err := exec.Run(t.Context(), ".", "rev-list", "--count", "HEAD")
	testutil.FailErr(t, "host rev-list after worker commit", err)
	if strings.TrimSpace(countAfter) != "2" {
		t.Fatalf("shallow rev-list --count HEAD after worker commit = %q, want 2", strings.TrimSpace(countAfter))
	}
}

func TestGitExecutorPreservesSubmodulesAndIgnoresSubmoduleAlternates(t *testing.T) {
	fix := buildRichRepoFixture(t)
	secret := filepath.Join(fix.tmpDir, "secret")
	testutil.FailErr(t, "mkdir secret", os.MkdirAll(secret, 0o755))
	testutil.FailErr(t, "write secret", os.WriteFile(filepath.Join(secret, "s.txt"), []byte("secret\n"), 0o644))
	gittest.InitCommit(t, secret, "secret")
	secretHead := strings.TrimSpace(gittest.Run(t, secret, "rev-parse", "HEAD"))

	mgr := newTestManager(t, fix.tmpDir)
	newMountedViewWithManager(t, mgr, "view-sub", fix.trunkDir)
	exec := NewGitExecutor(mgr, "view-sub")

	subStatus, err := exec.Run(t.Context(), ".", "submodule", "status")
	testutil.FailErr(t, "submodule status", err)
	if !strings.Contains(subStatus, "sub") {
		t.Fatalf("expected sub in submodule status, got %q", subStatus)
	}
	subLog, err := exec.Run(t.Context(), "sub", "log", "--oneline", "-n", "1")
	testutil.FailErr(t, "submodule log", err)
	if !strings.Contains(subLog, "sub initial commit") {
		t.Fatalf("unexpected submodule log: %q", subLog)
	}

	subGitDir, err := readyPrivateGitDir(t.Context(), mgr, "view-sub", "sub")
	testutil.FailErr(t, "ready sub git dir", err)
	testutil.FailErr(t, "tamper sub alternates", os.WriteFile(
		filepath.Join(subGitDir, "objects", "info", "alternates"),
		[]byte(mgr.store.ObjectsDir()+"\n"+filepath.Join(secret, ".git", "objects")+"\n"),
		0o644,
	))
	if out, err := exec.Run(t.Context(), "sub", "cat-file", "-p", secretHead); err == nil {
		t.Fatalf("GitExecutor obeyed tampered submodule alternates:\n%s", out)
	}
}

func TestGitExecutorRestoreRefsAtomicBatch(t *testing.T) {
	h, _ := newReattachedMaterializedHostileRepo(t)
	exec := NewGitExecutor(h.mgr, h.viewID)

	// 1. Atomic failure: an invalid OID in the batch must leave none of the new refs created.
	badRefs := map[string]string{
		"refs/heads/batch-ok":  h.head,
		"refs/heads/batch-bad": strings.Repeat("f", 40),
	}
	if err := exec.RestoreRefs(t.Context(), ".", "refs/heads/batch-ok", h.head, badRefs); err == nil {
		t.Fatalf("expected RestoreRefs to fail on invalid OID")
	}
	if out, err := exec.Run(t.Context(), ".", "rev-parse", "--verify", "refs/heads/batch-ok"); err == nil {
		t.Fatalf("RestoreRefs partially created refs/heads/batch-ok=%q after batch failure", strings.TrimSpace(out))
	}

	// 2. Successful batch: updates multiple refs, symbolic HEAD, and index in one staging.
	goodRefs := map[string]string{
		"refs/heads/batch-a": h.head,
		"refs/heads/batch-b": h.head,
	}
	testutil.FailErr(t, "RestoreRefs symbolic", exec.RestoreRefs(t.Context(), ".", "refs/heads/batch-a", h.head, goodRefs))
	for ref := range goodRefs {
		got, err := exec.Run(t.Context(), ".", "rev-parse", ref)
		testutil.FailErr(t, "rev-parse "+ref, err)
		if strings.TrimSpace(got) != h.head {
			t.Fatalf("%s = %q, want %s", ref, strings.TrimSpace(got), h.head)
		}
	}
	sym, err := exec.Run(t.Context(), ".", "symbolic-ref", "HEAD")
	testutil.FailErr(t, "symbolic-ref HEAD", err)
	if strings.TrimSpace(sym) != "refs/heads/batch-a" {
		t.Fatalf("HEAD = %q, want refs/heads/batch-a", strings.TrimSpace(sym))
	}

	// 3. Detached HEAD batch.
	testutil.FailErr(t, "RestoreRefs detached", exec.RestoreRefs(t.Context(), ".", "", h.head, map[string]string{
		"refs/heads/batch-c": h.head,
	}))
	if _, err := exec.Run(t.Context(), ".", "symbolic-ref", "HEAD"); err == nil {
		t.Fatalf("expected detached HEAD")
	}
	detachedHead, err := exec.Run(t.Context(), ".", "rev-parse", "HEAD")
	testutil.FailErr(t, "rev-parse detached HEAD", err)
	if strings.TrimSpace(detachedHead) != h.head {
		t.Fatalf("detached HEAD = %q, want %s", strings.TrimSpace(detachedHead), h.head)
	}
}
