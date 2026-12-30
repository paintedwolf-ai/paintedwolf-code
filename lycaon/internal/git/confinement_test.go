package git

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/testutil"
)

func initMinimalGitRepo(t *testing.T) (repoDir, gitDir string) {
	t.Helper()
	repoDir = t.TempDir()
	gitDir = filepath.Join(repoDir, ".git")
	testutil.FailErr(t, "mkdir refs/heads", os.MkdirAll(filepath.Join(gitDir, "refs", "heads"), 0o755))
	testutil.FailErr(t, "write HEAD", os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600))
	return repoDir, gitDir
}

func TestClearBisectRefsFastConfinesSymlinks(t *testing.T) {
	t.Run("removes normal bisect refs", func(t *testing.T) {
		repoDir, gitDir := initMinimalGitRepo(t)
		bisectDir := filepath.Join(gitDir, "refs", "bisect")
		testutil.FailErr(t, "mkdir refs/bisect", os.MkdirAll(bisectDir, 0o755))
		refFile := filepath.Join(bisectDir, "bad")
		testutil.FailErr(t, "write bisect ref", os.WriteFile(refFile, []byte("1111111111111111111111111111111111111111\n"), 0o600))

		if _, cleared := clearBisectRefsFast(repoDir); !cleared {
			t.Fatal("clearBisectRefsFast returned false for normal refs/bisect")
		}
		if _, err := os.Stat(refFile); !os.IsNotExist(err) {
			t.Fatalf("expected bisect ref removed, stat err = %v", err)
		}
	})

	t.Run("refuses symlinked refs/bisect directory", func(t *testing.T) {
		repoDir, gitDir := initMinimalGitRepo(t)
		outside := t.TempDir()
		victim := filepath.Join(outside, "victim.txt")
		testutil.FailErr(t, "write victim", os.WriteFile(victim, []byte("keep"), 0o600))
		testutil.FailErr(t, "symlink refs/bisect", os.Symlink(outside, filepath.Join(gitDir, "refs", "bisect")))

		if _, cleared := clearBisectRefsFast(repoDir); cleared {
			t.Fatal("clearBisectRefsFast accepted symlinked refs/bisect")
		}
		if _, err := os.Stat(victim); err != nil {
			t.Fatalf("external file was deleted or inaccessible: %v", err)
		}
	})

	t.Run("refuses symlinked refs directory", func(t *testing.T) {
		repoDir, gitDir := initMinimalGitRepo(t)
		outside := t.TempDir()
		outsideBisect := filepath.Join(outside, "bisect")
		testutil.FailErr(t, "mkdir outside bisect", os.MkdirAll(outsideBisect, 0o755))
		victim := filepath.Join(outsideBisect, "victim.txt")
		testutil.FailErr(t, "write victim", os.WriteFile(victim, []byte("keep"), 0o600))

		testutil.FailErr(t, "remove refs", os.RemoveAll(filepath.Join(gitDir, "refs")))
		testutil.FailErr(t, "symlink refs", os.Symlink(outside, filepath.Join(gitDir, "refs")))

		if _, cleared := clearBisectRefsFast(repoDir); cleared {
			t.Fatal("clearBisectRefsFast accepted symlinked refs directory")
		}
		if _, err := os.Stat(victim); err != nil {
			t.Fatalf("external file was deleted or inaccessible: %v", err)
		}
	})

	t.Run("swapping refs/bisect between enumeration and removal cannot touch swapped directory", func(t *testing.T) {
		repoDir, gitDir := initMinimalGitRepo(t)
		bisectDir := filepath.Join(gitDir, "refs", "bisect")
		testutil.FailErr(t, "mkdir refs/bisect", os.MkdirAll(bisectDir, 0o755))
		origRef := filepath.Join(bisectDir, "bad")
		testutil.FailErr(t, "write bisect ref", os.WriteFile(origRef, []byte("1111111111111111111111111111111111111111\n"), 0o600))

		outside := t.TempDir()
		victim := filepath.Join(outside, "bad")
		testutil.FailErr(t, "write victim", os.WriteFile(victim, []byte("keep-outside"), 0o600))
		movedAside := filepath.Join(gitDir, "refs", "bisect-moved")

		prevHook := clearBisectRefsAfterReadDir
		swapped := false
		clearBisectRefsAfterReadDir = func() {
			swapped = true
			if err := os.Rename(bisectDir, movedAside); err != nil {
				t.Errorf("rename bisect dir: %v", err)
				return
			}
			if err := os.Symlink(outside, bisectDir); err != nil {
				t.Errorf("symlink swapped bisect dir: %v", err)
			}
		}
		t.Cleanup(func() { clearBisectRefsAfterReadDir = prevHook })

		if _, cleared := clearBisectRefsFast(repoDir); !cleared {
			t.Fatal("clearBisectRefsFast returned false during handle-pinned removal")
		}
		if !swapped {
			t.Fatal("swap hook was not invoked")
		}
		if _, err := os.Stat(victim); err != nil {
			t.Fatalf("swapped external victim was touched: %v", err)
		}
		if _, err := os.Stat(filepath.Join(movedAside, "bad")); !os.IsNotExist(err) {
			t.Fatalf("expected original pinned directory entry removed, stat err = %v", err)
		}
	})
}

func TestPackedRefsConfinementBoundsAndLinkedWorktree(t *testing.T) {
	const oid = "0123456789abcdef0123456789abcdef01234567"

	t.Run("valid packed-refs and bisect detection", func(t *testing.T) {
		repoDir, gitDir := initMinimalGitRepo(t)
		packed := "# pack-refs with: peeled fully-peeled sorted\n" + oid + " refs/heads/packed\n"
		testutil.FailErr(t, "write packed-refs", os.WriteFile(filepath.Join(gitDir, "packed-refs"), []byte(packed), 0o600))

		got, ok, err := ResolveFullRef(t.Context(), repoDir, "refs/heads/packed")
		testutil.FailErr(t, "ResolveFullRef packed", err)
		if !ok || got != oid {
			t.Fatalf("ResolveFullRef(packed) = (%q, %v) want (%q, true)", got, ok, oid)
		}

		packedWithBisect := packed + oid + " refs/bisect/bad\n"
		testutil.FailErr(t, "write packed-refs with bisect", os.WriteFile(filepath.Join(gitDir, "packed-refs"), []byte(packedWithBisect), 0o600))
		if _, cleared := clearBisectRefsFast(repoDir); cleared {
			t.Fatal("clearBisectRefsFast returned true when packed-refs contains refs/bisect/")
		}
		var state BisectState
		if ok, err := readBisectRefsFast(repoDir, &state); err != nil || ok {
			t.Fatalf("readBisectRefsFast returned (%v, %v) when packed-refs contains refs/bisect/", ok, err)
		}
	})

	t.Run("symlinked packed-refs refused", func(t *testing.T) {
		repoDir, gitDir := initMinimalGitRepo(t)
		outside := filepath.Join(t.TempDir(), "external-packed-refs")
		testutil.FailErr(t, "write external packed-refs", os.WriteFile(outside, []byte(oid+" refs/heads/packed\n"), 0o600))
		testutil.FailErr(t, "symlink packed-refs", os.Symlink(outside, filepath.Join(gitDir, "packed-refs")))

		if _, _, err := ResolveFullRef(t.Context(), repoDir, "refs/heads/packed"); !errors.Is(err, ErrUnsafeGitStorage) {
			t.Fatalf("ResolveFullRef with symlinked packed-refs = %v, want ErrUnsafeGitStorage", err)
		}
		if _, cleared := clearBisectRefsFast(repoDir); cleared {
			t.Fatal("clearBisectRefsFast ignored symlinked packed-refs error")
		}
		var state BisectState
		if ok, err := readBisectRefsFast(repoDir, &state); err != nil || ok {
			t.Fatalf("readBisectRefsFast ignored symlinked packed-refs error: (%v, %v)", ok, err)
		}
	})

	t.Run("oversized packed-refs refused", func(t *testing.T) {
		repoDir, gitDir := initMinimalGitRepo(t)
		prevLimit := maxPackedRefsBytes
		maxPackedRefsBytes = 128
		t.Cleanup(func() { maxPackedRefsBytes = prevLimit })

		oversized := strings.Repeat(oid+" refs/heads/branch\n", 10)
		testutil.FailErr(t, "write oversized packed-refs", os.WriteFile(filepath.Join(gitDir, "packed-refs"), []byte(oversized), 0o600))

		repo := gitrepo.Repo{Root: repoDir, GitDir: gitDir, CommonDir: gitDir}
		if _, err := resolveRef(repo, "refs/heads/branch"); err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("oversized packed-refs err = %v want exceeds error", err)
		}
		if _, cleared := clearBisectRefsFast(repoDir); cleared {
			t.Fatal("clearBisectRefsFast ignored oversized packed-refs error")
		}
		var state BisectState
		if ok, err := readBisectRefsFast(repoDir, &state); err != nil || ok {
			t.Fatalf("readBisectRefsFast ignored oversized packed-refs error: (%v, %v)", ok, err)
		}
	})

	t.Run("linked worktree resolves common packed-refs and clears only its own bisect refs", func(t *testing.T) {
		_, commonGitDir := initMinimalGitRepo(t)
		testutil.FailErr(t, "write common packed-refs", os.WriteFile(
			filepath.Join(commonGitDir, "packed-refs"),
			[]byte(oid+" refs/heads/shared\n"), 0o600,
		))
		commonBisectDir := filepath.Join(commonGitDir, "refs", "bisect")
		testutil.FailErr(t, "mkdir common refs/bisect", os.MkdirAll(commonBisectDir, 0o755))
		commonBisectRef := filepath.Join(commonBisectDir, "bad")
		testutil.FailErr(t, "write common bisect ref", os.WriteFile(commonBisectRef, []byte(oid+"\n"), 0o600))

		wtGitDir := filepath.Join(commonGitDir, "worktrees", "wt1")
		wtBisectDir := filepath.Join(wtGitDir, "refs", "bisect")
		testutil.FailErr(t, "mkdir worktree refs/bisect", os.MkdirAll(wtBisectDir, 0o755))
		wtBisectRef := filepath.Join(wtBisectDir, "bad")
		testutil.FailErr(t, "write wt bisect ref", os.WriteFile(wtBisectRef, []byte(oid+"\n"), 0o600))
		testutil.FailErr(t, "write commondir", os.WriteFile(filepath.Join(wtGitDir, "commondir"), []byte("../..\n"), 0o600))
		testutil.FailErr(t, "write wt HEAD", os.WriteFile(filepath.Join(wtGitDir, "HEAD"), []byte("ref: refs/heads/shared\n"), 0o600))

		ownRef := filepath.Join(wtGitDir, "refs", "bisect", "bad")
		testutil.FailErr(t, "mkdir worktree refs/bisect", os.MkdirAll(filepath.Dir(ownRef), 0o755))
		testutil.FailErr(t, "write worktree bisect ref", os.WriteFile(ownRef, []byte(oid+"\n"), 0o600))

		wtDir := t.TempDir()
		testutil.FailErr(t, "write wt .git file", os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: "+wtGitDir+"\n"), 0o600))

		got, ok, err := ResolveFullRef(t.Context(), wtDir, "refs/heads/shared")
		testutil.FailErr(t, "ResolveFullRef in linked worktree", err)
		if !ok || got != oid {
			t.Fatalf("linked worktree ResolveFullRef = (%q, %v) want (%q, true)", got, ok, oid)
		}
		if _, cleared := clearBisectRefsFast(wtDir); !cleared {
			t.Fatal("clearBisectRefsFast failed in linked worktree")
		}
		if _, err := os.Stat(ownRef); !os.IsNotExist(err) {
			t.Fatalf("bisect ref of the linked worktree is left, stat err = %v", err)
		}
		if _, err := os.Stat(bisectRef); err != nil {
			t.Fatalf("bisect ref of the main worktree is gone: %v", err)
		}
	})
}

func TestResolveRefConfinesSymlinksCapsSizeAndStopsCycles(t *testing.T) {
	const oid = "0123456789abcdef0123456789abcdef01234567"
	repoDir, gitDir := initMinimalGitRepo(t)
	repo := gitrepo.Repo{Root: repoDir, GitDir: gitDir, CommonDir: gitDir}

	headsDir := filepath.Join(gitDir, "refs", "heads")
	testutil.FailErr(t, "write main ref", os.WriteFile(filepath.Join(headsDir, "main"), []byte(oid+"\n"), 0o600))
	testutil.FailErr(t, "write alias ref", os.WriteFile(filepath.Join(headsDir, "alias"), []byte("ref: refs/heads/main\n"), 0o600))

	got, err := resolveRef(repo, "refs/heads/alias")
	testutil.FailErr(t, "resolve valid symref", err)
	if got != oid {
		t.Fatalf("resolveRef(alias) = %q want %q", got, oid)
	}

	// Cyclic symref must fail cleanly via depth limit.
	testutil.FailErr(t, "write cycle-a", os.WriteFile(filepath.Join(headsDir, "cycle-a"), []byte("ref: refs/heads/cycle-b\n"), 0o600))
	testutil.FailErr(t, "write cycle-b", os.WriteFile(filepath.Join(headsDir, "cycle-b"), []byte("ref: refs/heads/cycle-a\n"), 0o600))
	if _, err := resolveRef(repo, "refs/heads/cycle-a"); err == nil || !strings.Contains(err.Error(), "depth limit") {
		t.Fatalf("cyclic symref err = %v want depth limit error", err)
	}

	// A loose file that holds no object hides an older packed value.
	testutil.FailErr(t, "write damaged ref", os.WriteFile(filepath.Join(headsDir, "damaged"), []byte("damaged\n"), 0o600))
	testutil.FailErr(t, "write packed-refs", os.WriteFile(filepath.Join(gitDir, "packed-refs"), []byte(oid+" refs/heads/damaged\n"), 0o600))
	if got, exists, err := ResolveFullRef(t.Context(), repoDir, "refs/heads/damaged"); err == nil {
		t.Fatalf("damaged ref = %q, %t, want an error", got, exists)
	}

	// Symlink ref pointing outside .git must be refused.
	outside := filepath.Join(t.TempDir(), "external-oid")
	testutil.FailErr(t, "write external oid", os.WriteFile(outside, []byte(oid+"\n"), 0o600))
	testutil.FailErr(t, "symlink ref", os.Symlink(outside, filepath.Join(headsDir, "escape")))
	if _, err := resolveRef(repo, "refs/heads/escape"); err == nil {
		t.Fatal("symlink loose ref succeeded")
	}

	// Oversized loose ref must be rejected before unbounded allocation.
	oversized := strings.Repeat("a", maxLooseRefBytes+128)
	testutil.FailErr(t, "write oversized ref", os.WriteFile(filepath.Join(headsDir, "huge"), []byte(oversized), 0o600))
	if _, err := resolveRef(repo, "refs/heads/huge"); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversized loose ref err = %v want exceeds error", err)
	}
}
