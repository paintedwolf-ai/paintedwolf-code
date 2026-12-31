package persistence

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestLedgerGitPositionDistinguishesAbsentUnbornCommittedAndBrokenRepositories(t *testing.T) {
	root := t.TempDir()
	reader := gitStateReader{}
	if got := reader.HeadState(t.Context(), root); got.Repo != gitstate.RepoAbsent {
		t.Fatalf("plain directory position=%+v", got)
	}
	gitDir := filepath.Join(root, ".git")
	testutil.FailErr(t, "create repository refs", os.MkdirAll(filepath.Join(gitDir, "refs", "heads"), 0700))
	testutil.FailErr(t, "create repository objects", os.MkdirAll(filepath.Join(gitDir, "objects"), 0700))
	testutil.FailErr(t, "write branch identity", os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0600))
	if got := reader.HeadState(t.Context(), root); got.Repo != gitstate.RepoPresent || got.HeadCommit != "" || got.HeadRef != "main" {
		t.Fatalf("unborn repository position=%+v", got)
	}
	const commit = "0123456789abcdef0123456789abcdef01234567"
	testutil.FailErr(t, "write committed branch", os.WriteFile(filepath.Join(gitDir, "refs", "heads", "main"), []byte(commit+"\n"), 0600))
	if got := reader.HeadState(t.Context(), root); got.Repo != gitstate.RepoPresent || got.HeadCommit != commit || got.HeadRef != "main" {
		t.Fatalf("committed repository position=%+v", got)
	}
	testutil.FailErr(t, "damage committed branch", os.WriteFile(filepath.Join(gitDir, "refs", "heads", "main"), []byte("damaged\n"), 0600))
	if got := reader.HeadState(t.Context(), root); got.Repo != gitstate.RepoUnreadable {
		t.Fatalf("a branch that cannot be read was reported as one without commits: %+v", got)
	}
	testutil.FailErr(t, "remove unreadable head", os.Remove(filepath.Join(gitDir, "HEAD")))
	if got := reader.HeadState(t.Context(), root); got.Repo != gitstate.RepoUnreadable || got.HeadCommit != "" {
		t.Fatalf("broken repository was reported absent or committed:%+v", got)
	}
}

func TestGitStateReaderReportsUnreadableOnCorruptBranchRef(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "mkdir refs", os.MkdirAll(filepath.Join(root, ".git", "refs", "heads"), 0700))
	testutil.FailErr(t, "write HEAD", os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0600))
	testutil.FailErr(t, "write empty branch ref", os.WriteFile(filepath.Join(root, ".git", "refs", "heads", "main"), nil, 0600))

	state := (gitStateReader{}).HeadState(t.Context(), root)
	if state.Repo != gitstate.RepoUnreadable {
		t.Fatalf("HeadState = %+v, want RepoUnreadable for corrupt empty branch ref", state)
	}
}

func TestLedgerGitPositionIsReadFromTables(t *testing.T) {
	root := t.TempDir()
	reader := gitStateReader{}
	gittest.Run(t, root, "init", "--ref-format=reftable")
	if got := reader.HeadState(t.Context(), root); got.Repo != gitstate.RepoPresent || got.HeadCommit != "" {
		t.Fatalf("unborn repository position=%+v", got)
	}
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(root, "a.txt"), []byte("one\n"), 0600))
	gittest.CommitAll(t, root, "Initial")
	want := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	if got := reader.HeadState(t.Context(), root); got.Repo != gitstate.RepoPresent || got.HeadCommit != want {
		t.Fatalf("committed repository position=%+v, want %s", got, want)
	}
}

func TestLedgerGitPositionIsReadInACheckoutWithLinkedStorage(t *testing.T) {
	source, dir := t.TempDir(), filepath.Join(t.TempDir(), "workdir")
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(source, "a.txt"), []byte("one\n"), 0600))
	gittest.InitCommit(t, source, "Initial")
	gittest.NewWorkdir(t, source, dir)
	gittest.Run(t, dir, "checkout", "-b", "other")
	gittest.Run(t, dir, "commit", "--allow-empty", "-m", "Second")
	want := strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "HEAD"))
	if got := (gitStateReader{}).HeadState(t.Context(), dir); got.Repo != gitstate.RepoPresent || got.HeadCommit != want || got.HeadRef != "other" {
		t.Fatalf("position=%+v, want %s on other", got, want)
	}
}
