//go:build !windows

package gitrepo_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// Whoever can write to a project can put anything under the names Git uses.
func TestRepositoryIsReadFromOrdinaryFilesOnly(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve the test folder", err)
	main, linked := filepath.Join(base, "main"), filepath.Join(base, "linked")
	bare, bareTree, borrower := filepath.Join(base, "bare.git"), filepath.Join(base, "bare-tree"), filepath.Join(base, "borrower")
	testutil.FailErr(t, "create the project", os.Mkdir(main, 0o700))
	initCommittedRepo(t, main)
	runGit(t, main, "worktree", "add", "-b", "side", linked)
	runGit(t, base, "clone", "--bare", main, bare)
	runGit(t, bare, "worktree", "add", "--detach", bareTree)
	runGit(t, base, "clone", "--shared", main, borrower)
	testutil.FailErr(t, "write the exclusions", gitrepo.EnsureRecoveryExcluded(main))
	common := filepath.Join(main, ".git")
	admin := filepath.Join(common, "worktrees", "linked")
	branch := runGit(t, main, "branch", "--show-current")

	when := func(ok bool) string {
		if ok {
			return "yes"
		}
		return ""
	}
	sharedCommon := func() string {
		repo, err := gitrepo.Discover(linked)
		return when(err == nil && repo.CommonDir == common)
	}
	registered := func() string {
		_, ok := gitrepo.VerifyRegisteredCheckout(common, linked)
		return when(ok)
	}
	resolver := gitrepo.NewCheckoutResolver([]gitrepo.AttachedRoot{{ID: "root", Path: main}})
	resolved := func() string {
		binding, ok := resolver.Resolve(linked, linked)
		return when(ok && binding.CheckoutRoot == linked)
	}
	for name, file := range map[string]struct {
		path  string
		limit int64
		read  func() string
	}{
		"work tree pointer": {filepath.Join(linked, ".git"), gitrepo.MaxRefBytes, sharedCommon},
		"common folder":     {filepath.Join(admin, "commondir"), gitrepo.MaxRefBytes, sharedCommon},
		"registration":      {filepath.Join(admin, "gitdir"), gitrepo.MaxRefBytes, registered},
		"attached pointer":  {filepath.Join(linked, ".git"), gitrepo.MaxRefBytes, resolved},
		"attached common":   {filepath.Join(admin, "commondir"), gitrepo.MaxRefBytes, resolved},
		"attached reverse":  {filepath.Join(admin, "gitdir"), gitrepo.MaxRefBytes, resolved},
		"checked-out branch": {filepath.Join(admin, "HEAD"), gitrepo.MaxRefBytes, func() string {
			branch, _, _ := gitrepo.ReadCheckoutHead(common, admin)
			return branch
		}},
		"branch commit": {filepath.Join(common, "refs", "heads", branch), gitrepo.MaxRefBytes, func() string {
			_, commit, _ := gitrepo.ReadCheckoutHead(common, common)
			return commit
		}},
		"configuration": {filepath.Join(bare, "config"), gitrepo.MaxConfigBytes, func() string {
			_, _, isBare, _ := gitrepo.CommonRepository(bareTree)
			return when(isBare)
		}},
		"alternates": {filepath.Join(borrower, ".git", "objects", "info", "alternates"), gitrepo.MaxConfigBytes, func() string {
			_, shared, _ := gitrepo.RepositoryDirs(borrower)
			return strings.Join(shared, ",")
		}},
		"exclusions": {filepath.Join(common, "info", "exclude"), gitrepo.MaxConfigBytes, func() string {
			return when(gitrepo.EnsureRecoveryExcluded(main) == nil)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			gittest.RequireOrdinaryFile(t, file.path, file.limit, file.read)
		})
	}
}

// A device that never ends and a file of exactly the limit mark the two edges.
func TestRepositoryFileLimits(t *testing.T) {
	dir := t.TempDir()
	endless, full := filepath.Join(dir, "endless"), filepath.Join(dir, "full")
	testutil.FailErr(t, "link an endless device", os.Symlink("/dev/zero", endless))
	testutil.FailErr(t, "write a full file", os.WriteFile(full, []byte("12345678"), 0o600))
	if _, err := gitrepo.File(endless).Read(8); !errors.Is(err, gitrepo.ErrNotAFile) {
		t.Errorf("endless device: %v", err)
	}
	if raw, err := gitrepo.File(full).Read(8); err != nil || len(raw) != 8 {
		t.Errorf("file at the limit: %d bytes, %v", len(raw), err)
	}
	if _, err := gitrepo.File(full).Read(7); !errors.Is(err, gitrepo.ErrFileTooLarge) {
		t.Errorf("file over the limit: %v", err)
	}
}
