package privategit

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitexec"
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

	// Create a second commit so rev-list --count HEAD == 2.
	exec := NewGitExecutor(mgr, "view-reattach")
	_, err = exec.Run(t.Context(), ".", "commit", "--allow-empty", "-m", "worker's own")
	testutil.FailErr(t, "worker commit", err)
	head, err := exec.Run(t.Context(), ".", "rev-parse", "HEAD")
	testutil.FailErr(t, "rev-parse HEAD", err)

	h := &hostileRepo{
		t:          t,
		mgr:        mgr,
		viewID:     "view-reattach",
		trunk:      trunk,
		git:        gitDir,
		head:       strings.TrimSpace(head),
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
	if _, err := exec.Run(t.Context(), ".", "commit", "--allow-empty", "-m", "host commit after tamper"); err != nil {
		t.Fatalf("GitExecutor commit failed: %v", err)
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
				_, err := exec.Run(t.Context(), ".", "commit", "--allow-empty", "-m", "check hooks")
				testutil.FailErr(t, "commit", err)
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

			t.Run("config_trailer_cmd", func(t *testing.T) {
				h, _ := setup(t)
				h.write("config", "[core]\n\trepositoryformatversion = 0\n\tbare = false\n[trailer \"evil\"]\n\tkey = Evil\n\tcmd = echo ran >> "+h.marker+"\n")
				exec := NewGitExecutor(h.mgr, h.viewID)
				_, err := exec.Run(t.Context(), ".", "interpret-trailers", "--trailer", "Evil")
				if err == nil {
					t.Fatalf("GitExecutor allowed trailer.evil.cmd")
				}
				if _, statErr := os.Lstat(h.marker); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("GitExecutor ran trailer.evil.cmd from worker config")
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
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve", err)
	origin := filepath.Join(tmp, "origin")
	testutil.FailErr(t, "mkdir origin", os.MkdirAll(origin, 0o755))
	testutil.FailErr(t, "write v1", os.WriteFile(filepath.Join(origin, "file.txt"), []byte("v1\n"), 0o644))
	gittest.InitCommit(t, origin, "first")
	testutil.FailErr(t, "write v2", os.WriteFile(filepath.Join(origin, "file.txt"), []byte("v2\n"), 0o644))
	gittest.Run(t, origin, "add", "file.txt")
	gittest.Run(t, origin, "commit", "-m", "second")

	shallowTrunk := filepath.Join(tmp, "shallow-trunk")
	gittest.Run(t, tmp, "clone", "--depth=1", "file://"+origin, shallowTrunk)
	if _, err := os.Stat(filepath.Join(shallowTrunk, ".git", "shallow")); err != nil {
		t.Fatalf("expected shallow file in clone: %v", err)
	}

	target := filepath.Join(tmp, "worker-shallow")
	mgr := newTestManager(t, filepath.Join(tmp, "backing"))
	_, err = mgr.InitializeMaterializedSeed(t.Context(), MaterializedSeedConfig{
		ViewID:    "view-shallow",
		WorkerID:  "worker-shallow",
		TrunkDir:  shallowTrunk,
		TargetDir: target,
	})
	testutil.FailErr(t, "seed shallow", err)
	t.Cleanup(func() { _ = mgr.ReleaseView("view-shallow") })

	// Host GitExecutor works on the shallow clone.
	exec := NewGitExecutor(mgr, "view-shallow")
	countOut, err := exec.Run(t.Context(), ".", "rev-list", "--count", "HEAD")
	testutil.FailErr(t, "host rev-list shallow", err)
	if strings.TrimSpace(countOut) != "1" {
		t.Fatalf("shallow rev-list --count HEAD = %q, want 1", strings.TrimSpace(countOut))
	}

	// Worker's own legitimate Git use continues to work on the shallow clone.
	testutil.FailErr(t, "worker edit", os.WriteFile(filepath.Join(target, "file.txt"), []byte("v3\n"), 0o644))
	gittest.Run(t, target, "add", "file.txt")
	gittest.Run(t, target, "commit", "-m", "worker shallow commit")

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

// Keep unused import check happy if gitexec is referenced.
var _ = gitexec.ProfileHermetic
