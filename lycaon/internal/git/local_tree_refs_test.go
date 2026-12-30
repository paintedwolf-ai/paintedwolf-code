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
		if oid, ok, err := git.ResolveFullRef(t.Context(), root, branch); err == nil {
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
		if oid, ok, err := git.ResolveFullRef(t.Context(), root, branch); err == nil {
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
		got, ok, err := git.ResolveFullRef(t.Context(), root, "refs/heads/foo")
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

		if got, ok, err := git.ResolveFullRef(t.Context(), root, "refs/heads/foo"); err != nil || ok || got != "" {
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

	if oid, ok, err := git.ResolveFullRef(t.Context(), root, "refs/remotes/origin/"+branch); err == nil {
		t.Fatalf("ResolveFullRef(refs/remotes/origin/%s) = (%q, %v, nil) for corrupt empty upstream ref, want error", branch, oid, ok)
	}
}

func TestPackedRefsDamagedLinesReturnReadError(t *testing.T) {
	setupRepo := func(t *testing.T) (string, string, string) {
		t.Helper()
		root := t.TempDir()
		gittest.Init(t, root)
		testutil.FailErr(t, "write v1", os.WriteFile(filepath.Join(root, "a.py"), []byte("def f(): return 1\n"), 0600))
		gittest.CommitAll(t, root, "v1")
		branch := strings.TrimSpace(gittest.Run(t, root, "symbolic-ref", "HEAD"))
		sha := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
		loose := filepath.Join(root, ".git", filepath.FromSlash(branch))
		testutil.FailErr(t, "remove loose branch ref", os.Remove(loose))
		return root, branch, sha
	}

	cases := []struct {
		name  string
		build func(sha, branch string) string
	}{
		{
			name:  "malformed_oid_before_match",
			build: func(sha, branch string) string { return "notanoid refs/heads/other\n" + sha + " " + branch + "\n" },
		},
		{
			name:  "malformed_oid_on_target",
			build: func(_, branch string) string { return "notanoid " + branch + "\n" },
		},
		{
			name:  "short_oid_on_target",
			build: func(sha, branch string) string { return sha[:12] + " " + branch + "\n" },
		},
		{
			name:  "extra_field_on_target",
			build: func(sha, branch string) string { return sha + " " + branch + " extra\n" },
		},
		{
			name:  "garbage_line_before_match",
			build: func(sha, branch string) string { return "garbage\n" + sha + " " + branch + "\n" },
		},
		{
			name:  "blank_line_before_match",
			build: func(sha, branch string) string { return "\n" + sha + " " + branch + "\n" },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, branch, sha := setupRepo(t)
			testutil.FailErr(t, "write damaged packed-refs", os.WriteFile(
				filepath.Join(root, ".git", "packed-refs"),
				[]byte(tc.build(sha, branch)),
				0600,
			))

			if oid, ok, err := git.ResolveFullRef(t.Context(), root, branch); err == nil {
				t.Fatalf("ResolveFullRef(%s) = (%q, %v, nil), want read error", branch, oid, ok)
			}
			if oid, err := git.ReadHeadSHA(root); err == nil || errors.Is(err, git.ErrRefNotFound) {
				t.Fatalf("ReadHeadSHA = (%q, %v), want read error (not ErrRefNotFound)", oid, err)
			}
			if tree, err := git.OpenLocalTree(root, 1<<20); err == nil {
				_ = tree.Close()
				t.Fatalf("OpenLocalTree succeeded on damaged packed-refs")
			} else if errors.Is(err, git.ErrNoLocalHistory) {
				t.Fatalf("OpenLocalTree = %v, want read error (not ErrNoLocalHistory)", err)
			}
		})
	}

	t.Run("extra_field_on_unrelated_branch_before_match_is_skipped", func(t *testing.T) {
		root, branch, sha := setupRepo(t)
		testutil.FailErr(t, "write packed-refs with unrelated extra field", os.WriteFile(
			filepath.Join(root, ".git", "packed-refs"),
			[]byte(sha+" refs/heads/other extra\n"+sha+" "+branch+"\n"),
			0600,
		))

		if oid, ok, err := git.ResolveFullRef(t.Context(), root, branch); err != nil || !ok || oid != sha {
			t.Fatalf("ResolveFullRef(%s) = (%q, %v, %v), want (%q, true, nil)", branch, oid, ok, err, sha)
		}
		if oid, err := git.ReadHeadSHA(root); err != nil || oid != sha {
			t.Fatalf("ReadHeadSHA = (%q, %v), want (%q, nil)", oid, err, sha)
		}
		tree, err := git.OpenLocalTree(root, 1<<20)
		testutil.FailErr(t, "OpenLocalTree with unrelated extra field", err)
		defer func() { _ = tree.Close() }()
		if tree.Revision() != sha {
			t.Fatalf("tree.Revision() = %q, want %q", tree.Revision(), sha)
		}
	})

	t.Run("valid_absent_branch_stays_not_found", func(t *testing.T) {
		root, branch, sha := setupRepo(t)
		testutil.FailErr(t, "write valid packed-refs", os.WriteFile(
			filepath.Join(root, ".git", "packed-refs"),
			[]byte("# pack-refs with: peeled\n"+sha+" refs/heads/other\n"),
			0600,
		))

		if oid, ok, err := git.ResolveFullRef(t.Context(), root, branch); err != nil || ok || oid != "" {
			t.Fatalf("ResolveFullRef(%s) = (%q, %v, %v), want (\"\", false, nil)", branch, oid, ok, err)
		}
		if _, err := git.ReadHeadSHA(root); !errors.Is(err, git.ErrRefNotFound) {
			t.Fatalf("ReadHeadSHA = %v, want ErrRefNotFound", err)
		}
		if tree, err := git.OpenLocalTree(root, 1<<20); err == nil {
			_ = tree.Close()
			t.Fatal("OpenLocalTree succeeded for absent packed branch")
		} else if !errors.Is(err, git.ErrNoLocalHistory) {
			t.Fatalf("OpenLocalTree = %v, want ErrNoLocalHistory", err)
		}
	})
}
