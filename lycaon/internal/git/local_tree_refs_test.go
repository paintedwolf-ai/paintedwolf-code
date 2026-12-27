package git_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestLocalTreeAndFastRefNeverMaskUnreadableOrEmptyRefs(t *testing.T) {
	t.Run("symlinked_branch_ref_with_older_packed_ref_is_read_error", func(t *testing.T) {
		root := t.TempDir()
		gittest.Init(t, root)
		testutil.FailErr(t, "write v1", os.WriteFile(filepath.Join(root, "a.py"), []byte("def f(): return 1\n"), 0600))
		gittest.CommitAll(t, root, "v1")
		gittest.Run(t, root, "pack-refs", "--all", "--prune")
		testutil.FailErr(t, "write v2", os.WriteFile(filepath.Join(root, "a.py"), []byte("def f(): return 2\n"), 0600))
		gittest.CommitAll(t, root, "v2")

		branch := strings.TrimSpace(gittest.Run(t, root, "symbolic-ref", "HEAD"))
		refPath := filepath.Join(root, ".git", filepath.FromSlash(branch))
		testutil.FailErr(t, "remove loose ref", os.Remove(refPath))
		testutil.FailErr(t, "replace loose ref with symlink", os.Symlink(filepath.Join(root, "a.py"), refPath))

		tree, err := git.OpenLocalTree(root, 1<<20)
		if err == nil {
			_ = tree.Close()
			t.Fatalf("OpenLocalTree succeeded with older packed commit %s despite symlinked branch ref", tree.Revision())
		}
		if errors.Is(err, git.ErrNoLocalHistory) {
			t.Fatalf("OpenLocalTree returned ErrNoLocalHistory for symlinked branch ref: %v", err)
		}
		if sha, err := git.ReadHeadSHA(root); err == nil {
			t.Fatalf("ReadHeadSHA fell back to packed commit %s despite symlinked branch ref", sha)
		}
		if oid, ok, err := git.ResolveFullRef(root, branch); err == nil {
			t.Fatalf("ResolveFullRef fell back to (%q, %v) despite symlinked branch ref", oid, ok)
		}
	})

	t.Run("symlinked_branch_ref_without_packed_ref_is_read_error", func(t *testing.T) {
		root := t.TempDir()
		gittest.Init(t, root)
		testutil.FailErr(t, "write v1", os.WriteFile(filepath.Join(root, "a.py"), []byte("def f(): return 1\n"), 0600))
		gittest.CommitAll(t, root, "v1")

		branch := strings.TrimSpace(gittest.Run(t, root, "symbolic-ref", "HEAD"))
		refPath := filepath.Join(root, ".git", filepath.FromSlash(branch))
		testutil.FailErr(t, "remove loose ref", os.Remove(refPath))
		testutil.FailErr(t, "replace loose ref with symlink", os.Symlink(filepath.Join(root, "a.py"), refPath))

		tree, err := git.OpenLocalTree(root, 1<<20)
		if err == nil {
			_ = tree.Close()
			t.Fatal("OpenLocalTree succeeded despite symlinked branch ref")
		}
		if errors.Is(err, git.ErrNoLocalHistory) {
			t.Fatalf("OpenLocalTree returned ErrNoLocalHistory for symlinked branch ref: %v", err)
		}
	})

	t.Run("head_as_directory_is_read_error", func(t *testing.T) {
		root := t.TempDir()
		gittest.Init(t, root)
		testutil.FailErr(t, "write v1", os.WriteFile(filepath.Join(root, "a.py"), []byte("def f(): return 1\n"), 0600))
		gittest.CommitAll(t, root, "v1")

		headPath := filepath.Join(root, ".git", "HEAD")
		testutil.FailErr(t, "remove HEAD", os.Remove(headPath))
		testutil.FailErr(t, "replace HEAD with dir", os.Mkdir(headPath, 0700))

		tree, err := git.OpenLocalTree(root, 1<<20)
		if err == nil {
			_ = tree.Close()
			t.Fatal("OpenLocalTree succeeded despite HEAD dir")
		}
		if errors.Is(err, git.ErrNoLocalHistory) {
			t.Fatalf("OpenLocalTree returned ErrNoLocalHistory for HEAD dir: %v", err)
		}
	})

	t.Run("empty_branch_file_with_older_packed_ref_is_read_error", func(t *testing.T) {
		root := t.TempDir()
		gittest.Init(t, root)
		testutil.FailErr(t, "write v1", os.WriteFile(filepath.Join(root, "a.py"), []byte("def f(): return 1\n"), 0600))
		gittest.CommitAll(t, root, "v1")
		gittest.Run(t, root, "pack-refs", "--all", "--prune")
		testutil.FailErr(t, "write v2", os.WriteFile(filepath.Join(root, "a.py"), []byte("def f(): return 2\n"), 0600))
		gittest.CommitAll(t, root, "v2")

		branch := strings.TrimSpace(gittest.Run(t, root, "symbolic-ref", "HEAD"))
		refPath := filepath.Join(root, ".git", filepath.FromSlash(branch))
		testutil.FailErr(t, "empty loose ref", os.WriteFile(refPath, nil, 0600))

		tree, err := git.OpenLocalTree(root, 1<<20)
		if err == nil {
			_ = tree.Close()
			t.Fatalf("OpenLocalTree fell back to older packed commit %s despite empty branch file", tree.Revision())
		}
		if errors.Is(err, git.ErrNoLocalHistory) {
			t.Fatalf("OpenLocalTree returned ErrNoLocalHistory for empty branch file: %v", err)
		}
		if sha, err := git.ReadHeadSHA(root); err == nil {
			t.Fatalf("ReadHeadSHA fell back to packed commit %s despite empty branch file", sha)
		}
		if oid, ok, err := git.ResolveFullRef(root, branch); err == nil {
			t.Fatalf("ResolveFullRef fell back to (%q, %v) despite empty branch file", oid, ok)
		}
	})

	t.Run("new_repo_without_commit_is_no_local_history", func(t *testing.T) {
		root := t.TempDir()
		gittest.Init(t, root)
		tree, err := git.OpenLocalTree(root, 1<<20)
		if err == nil {
			_ = tree.Close()
			t.Fatal("OpenLocalTree succeeded on unborn repo")
		}
		if !errors.Is(err, git.ErrNoLocalHistory) {
			t.Fatalf("OpenLocalTree error = %v, want ErrNoLocalHistory", err)
		}
	})

	t.Run("branch_only_in_packed_refs_succeeds", func(t *testing.T) {
		root := t.TempDir()
		gittest.Init(t, root)
		testutil.FailErr(t, "write v1", os.WriteFile(filepath.Join(root, "a.py"), []byte("def f(): return 1\n"), 0600))
		gittest.CommitAll(t, root, "v1")
		head := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
		gittest.Run(t, root, "pack-refs", "--all", "--prune")

		tree, err := git.OpenLocalTree(root, 1<<20)
		testutil.FailErr(t, "OpenLocalTree packed-only branch", err)
		defer func() { _ = tree.Close() }()
		if tree.Revision() != head {
			t.Fatalf("tree.Revision() = %q, want %q", tree.Revision(), head)
		}
	})
}

func TestLeftoverBranchFolderMatchesGitRevParse(t *testing.T) {
	t.Run("with_packed_ref", func(t *testing.T) {
		root := t.TempDir()
		gittest.Init(t, root)
		testutil.FailErr(t, "write v1", os.WriteFile(filepath.Join(root, "a.py"), []byte("def f(): return 1\n"), 0600))
		gittest.CommitAll(t, root, "v1")
		gittest.Run(t, root, "checkout", "-b", "foo")
		head := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
		gittest.Run(t, root, "pack-refs", "--all", "--prune")
		// Leftover nested folder at .git/refs/heads/foo/bar/ after foo/bar was deleted.
		testutil.FailErr(t, "leftover dir", os.MkdirAll(filepath.Join(root, ".git", "refs", "heads", "foo", "bar"), 0700))

		want := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "refs/heads/foo"))
		if want != head {
			t.Fatalf("git rev-parse refs/heads/foo = %q, want %q", want, head)
		}
		got, ok, err := git.ResolveFullRef(root, "refs/heads/foo")
		if err != nil || !ok || got != want {
			t.Fatalf("ResolveFullRef(refs/heads/foo) = (%q, %v, %v), want (%q, true, nil)", got, ok, err, want)
		}
		gotHead, err := git.ReadHeadSHA(root)
		if err != nil || gotHead != want {
			t.Fatalf("ReadHeadSHA = (%q, %v), want (%q, nil)", gotHead, err, want)
		}
		tree, err := git.OpenLocalTree(root, 1<<20)
		testutil.FailErr(t, "OpenLocalTree with leftover branch folder and packed ref", err)
		defer func() { _ = tree.Close() }()
		if tree.Revision() != want {
			t.Fatalf("tree.Revision() = %q, want %q", tree.Revision(), want)
		}
	})

	t.Run("without_packed_ref", func(t *testing.T) {
		root := t.TempDir()
		gittest.Init(t, root)
		testutil.FailErr(t, "write v1", os.WriteFile(filepath.Join(root, "a.py"), []byte("def f(): return 1\n"), 0600))
		gittest.CommitAll(t, root, "v1")
		testutil.FailErr(t, "leftover dir", os.MkdirAll(filepath.Join(root, ".git", "refs", "heads", "foo", "bar"), 0700))

		if got, ok, err := git.ResolveFullRef(root, "refs/heads/foo"); err != nil || ok || got != "" {
			t.Fatalf("ResolveFullRef(refs/heads/foo) = (%q, %v, %v), want (\"\", false, nil)", got, ok, err)
		}
		testutil.FailErr(t, "point HEAD to unborn foo", os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("ref: refs/heads/foo\n"), 0600))
		tree, err := git.OpenLocalTree(root, 1<<20)
		if err == nil {
			_ = tree.Close()
			t.Fatal("OpenLocalTree succeeded on unborn branch with leftover folder")
		}
		if !errors.Is(err, git.ErrNoLocalHistory) {
			t.Fatalf("OpenLocalTree error = %v, want ErrNoLocalHistory", err)
		}
	})
}

func TestReadAheadBehindReturnsErrorOnCorruptUpstreamRef(t *testing.T) {
	root := t.TempDir()
	gittest.Init(t, root)
	testutil.FailErr(t, "write v1", os.WriteFile(filepath.Join(root, "a.py"), []byte("def f(): return 1\n"), 0600))
	gittest.CommitAll(t, root, "v1")
	branch := strings.TrimPrefix(strings.TrimSpace(gittest.Run(t, root, "symbolic-ref", "HEAD")), "refs/heads/")
	gittest.Run(t, root, "config", "branch."+branch+".remote", "origin")
	gittest.Run(t, root, "config", "branch."+branch+".merge", "refs/heads/"+branch)
	upRef := filepath.Join(root, ".git", "refs", "remotes", "origin", branch)
	testutil.FailErr(t, "mkdir upstream ref", os.MkdirAll(filepath.Dir(upRef), 0700))
	testutil.FailErr(t, "write empty upstream ref", os.WriteFile(upRef, nil, 0600))

	if ab, err := git.ReadAheadBehind(root); err == nil {
		t.Fatalf("ReadAheadBehind returned (%+v, nil) for corrupt empty upstream ref, want error", ab)
	}
}
