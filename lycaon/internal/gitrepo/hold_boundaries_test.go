package gitrepo

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRepoAtAndGitDirPointerBoundaries(t *testing.T) {
	t.Run("directory .git resolves GitDir and CommonDir", func(t *testing.T) {
		root := t.TempDir()
		dotGit := filepath.Join(root, ".git")
		testutil.FailErr(t, "mkdir .git", os.MkdirAll(dotGit, 0o755))
		repo, err := repoAt(root)
		testutil.FailErr(t, "resolve repository", err)
		if repo.GitDir != dotGit || repo.CommonDir != dotGit {
			t.Fatalf("repoAt dir = %+v, want GitDir=CommonDir=%q", repo, dotGit)
		}
	})

	t.Run("readGitDirPointer validates gitdir prefix and bounds read", func(t *testing.T) {
		root := t.TempDir()
		target := filepath.Join(root, "actual-git")
		testutil.FailErr(t, "mkdir target", os.MkdirAll(target, 0o755))

		dot := filepath.Join(root, ".git")
		testutil.FailErr(t, "write valid gitfile", os.WriteFile(dot, []byte("gitdir: actual-git\nextra-ignored-line\n"), 0o644))
		got, err := readGitDirPointer(root, dot)
		if err != nil || filepath.Base(got) != "actual-git" {
			t.Fatalf("readGitDirPointer valid = %q, %v", got, err)
		}

		for _, bad := range []string{"not-a-pointer\n", "gitdir:   \n", strings.Repeat("x", 16384) + "\n"} {
			testutil.FailErr(t, "write bad gitfile", os.WriteFile(dot, []byte(bad), 0o644))
			if got, err := readGitDirPointer(root, dot); err == nil {
				t.Fatalf("readGitDirPointer(%q) = %q, want an error", bad[:min(20, len(bad))], got)
			}
		}
	})
}

func TestIsBareRepositoryBoundary(t *testing.T) {
	dir := t.TempDir()
	if isBareRepository(dir) {
		t.Fatal("empty dir reported as bare repository")
	}
	testutil.FailErr(t, "write HEAD", os.WriteFile(filepath.Join(dir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
	testutil.FailErr(t, "mkdir objects", os.MkdirAll(filepath.Join(dir, "objects"), 0o755))
	if isBareRepository(dir) {
		t.Fatal("dir missing refs reported as bare repository")
	}
	testutil.FailErr(t, "mkdir refs", os.MkdirAll(filepath.Join(dir, "refs"), 0o755))
	if !isBareRepository(dir) {
		t.Fatal("valid bare repository reported false")
	}
}
