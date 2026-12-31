package git

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func initScratchRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	initGitRepo(t, dir)
	return dir
}

// The path separator keeps dash-prefixed filenames out of option parsing.
func TestCommitStagesDashPrefixedPathAsLiteral(t *testing.T) {
	t.Parallel()
	dir := initScratchRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "-dash.txt"), []byte("x"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	mgr := NewManagerAt(t.TempDir())
	if _, err := mgr.Commit(context.Background(), dir, GitCommitOpts{Message: "add literal dash path", Paths: []string{"-dash.txt"}}); err != nil {
		testutil.FailErr(t, "Commit with dash-prefixed path", err)
	}
	status, err := mgr.Status(context.Background(), dir)
	testutil.FailErr(t, "Status", err)
	if status.Dirty {
		t.Fatalf("expected clean status after committing -dash.txt: %+v", status)
	}
}

func TestDiffStatRejectsFlagLikeRef(t *testing.T) {
	t.Parallel()
	dir := initScratchRepo(t)
	mgr := NewManagerAt(t.TempDir())
	if _, err := mgr.DiffStat(context.Background(), dir, GitDiffOpts{BaseRef: "--output=/tmp/pwned"}); err == nil {
		t.Fatal("DiffStat(--output=…) = nil, want error")
	}
	if _, err := os.Stat("/tmp/pwned"); err == nil {
		t.Fatal("--output ref was executed: /tmp/pwned exists")
	}
	if _, err := mgr.DiffStat(context.Background(), dir, GitDiffOpts{}); err != nil {
		t.Fatalf("DiffStat(empty ref) = %v, want nil", err)
	}
}

func TestValidateGitRefRejectsFlagLike(t *testing.T) {
	t.Parallel()
	for _, v := range []string{"", "   ", "-f", "--orphan", "-B"} {
		if err := validateGitRef(v, "branch"); err == nil {
			t.Fatalf("validateGitRef(%q) = nil, want error", v)
		}
	}
	for _, v := range []string{"main", "feature/x", "release-1.2", "HEAD~1"} {
		if err := validateGitRef(v, "branch"); err != nil {
			t.Fatalf("validateGitRef(%q) = %v, want nil", v, err)
		}
	}
}

func TestCloneRejectsExtTransportBeforeExec(t *testing.T) {
	t.Parallel()
	mgr := NewManagerAt(t.TempDir())
	err := mgr.Clone(context.Background(), "ext::sh -c 'echo pwned'", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "unsafe git transport") {
		t.Fatalf("Clone(ext::) = %v, want unsafe-transport error", err)
	}
}

func TestCheckoutRejectsFlagLikeBranch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := initScratchRepo(t)
	testutil.FailErr(t, "write fixture", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a\n"), 0o644))
	mgr := NewManagerAt(t.TempDir())
	_, err := mgr.Commit(ctx, dir, GitCommitOpts{Message: "base", Paths: []string{"a.txt"}})
	testutil.FailErr(t, "base commit", err)
	beforeBranch, err := mgr.Branch(ctx, dir)
	testutil.FailErr(t, "read initial branch", err)
	beforeHead, err := mgr.HeadSHA(ctx, dir)
	testutil.FailErr(t, "read initial HEAD", err)

	err = mgr.Checkout(ctx, dir, "--orphan")
	if err == nil || errors.Is(err, ErrNotRepository) || !strings.Contains(err.Error(), `invalid branch "--orphan"`) {
		t.Fatalf("Checkout(--orphan) = %v, want validateGitRef invalid branch error", err)
	}
	err = mgr.CreateBranch(ctx, dir, "-B")
	if err == nil || errors.Is(err, ErrNotRepository) || !strings.Contains(err.Error(), `invalid branch "-B"`) {
		t.Fatalf("CreateBranch(-B) = %v, want validateGitRef invalid branch error", err)
	}
	if gotBranch, bErr := mgr.Branch(ctx, dir); bErr != nil || gotBranch != beforeBranch {
		t.Fatalf("branch after rejected calls = %q (err %v), want unchanged %q", gotBranch, bErr, beforeBranch)
	}
	if gotHead, hErr := mgr.HeadSHA(ctx, dir); hErr != nil || gotHead != beforeHead {
		t.Fatalf("HEAD after rejected calls = %q (err %v), want unchanged %q", gotHead, hErr, beforeHead)
	}

	// Positive controls confirm valid branch creation and checkout work on the same repo.
	testutil.FailErr(t, "CreateBranch valid", mgr.CreateBranch(ctx, dir, "feature/valid"))
	if gotBranch, bErr := mgr.Branch(ctx, dir); bErr != nil || gotBranch != "feature/valid" {
		t.Fatalf("branch after CreateBranch = %q (err %v), want feature/valid", gotBranch, bErr)
	}
	testutil.FailErr(t, "Checkout valid", mgr.Checkout(ctx, dir, beforeBranch))
	if gotBranch, bErr := mgr.Branch(ctx, dir); bErr != nil || gotBranch != beforeBranch {
		t.Fatalf("branch after Checkout = %q (err %v), want %q", gotBranch, bErr, beforeBranch)
	}
}
