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
	t.Run("unreadable_branch_dir_with_older_packed_ref_is_read_error", func(t *testing.T) {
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
		testutil.FailErr(t, "replace loose ref with dir", os.Mkdir(refPath, 0700))

		tree, err := git.OpenLocalTree(root, 1<<20)
		if err == nil {
			_ = tree.Close()
			t.Fatalf("OpenLocalTree succeeded with older packed commit %s despite unreadable branch dir", tree.Revision())
		}
		if errors.Is(err, git.ErrNoLocalHistory) {
			t.Fatalf("OpenLocalTree returned ErrNoLocalHistory for unreadable branch dir: %v", err)
		}
		if sha, err := git.ReadHeadSHA(root); err == nil {
			t.Fatalf("ReadHeadSHA fell back to packed commit %s despite branch dir", sha)
		}
		if oid, ok, err := git.ResolveFullRef(root, branch); err == nil {
			t.Fatalf("ResolveFullRef fell back to (%q, %v) despite branch dir", oid, ok)
		}
	})

	t.Run("unreadable_branch_dir_without_packed_ref_is_read_error", func(t *testing.T) {
		root := t.TempDir()
		gittest.Init(t, root)
		testutil.FailErr(t, "write v1", os.WriteFile(filepath.Join(root, "a.py"), []byte("def f(): return 1\n"), 0600))
		gittest.CommitAll(t, root, "v1")

		branch := strings.TrimSpace(gittest.Run(t, root, "symbolic-ref", "HEAD"))
		refPath := filepath.Join(root, ".git", filepath.FromSlash(branch))
		testutil.FailErr(t, "remove loose ref", os.Remove(refPath))
		testutil.FailErr(t, "replace loose ref with dir", os.Mkdir(refPath, 0700))

		tree, err := git.OpenLocalTree(root, 1<<20)
		if err == nil {
			_ = tree.Close()
			t.Fatal("OpenLocalTree succeeded despite branch dir")
		}
		if errors.Is(err, git.ErrNoLocalHistory) {
			t.Fatalf("OpenLocalTree returned ErrNoLocalHistory for unreadable branch dir: %v", err)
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
