package git

import (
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

		if !clearBisectRefsFast(repoDir) {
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

		if clearBisectRefsFast(repoDir) {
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

		if clearBisectRefsFast(repoDir) {
			t.Fatal("clearBisectRefsFast accepted symlinked refs directory")
		}
		if _, err := os.Stat(victim); err != nil {
			t.Fatalf("external file was deleted or inaccessible: %v", err)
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
