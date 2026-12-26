package gitrelations_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitrelations"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReadViewDistinguishesUnbornBranchFromMissingObjectAndDamagedRef(t *testing.T) {
	// 1. Fresh repository with unborn branch: empty rows, zero gaps.
	t.Run("unborn_new_repo", func(t *testing.T) {
		dir := t.TempDir()
		runGitFixture(t, dir, "init", "-b", "main")
		r := gitrelations.NewReader(gitrelations.Config{RootID: "r-unborn", RootDir: dir})

		commits, gaps, err := r.Commits(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, "unborn commits", err)
		if len(commits) != 0 || len(gaps) != 0 {
			t.Fatalf("unborn commits = (%+v, gaps=%+v), want empty with no gaps", commits, gaps)
		}
		files, gaps, err := r.CommitFiles(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, "unborn commit_files", err)
		if len(files) != 0 || len(gaps) != 0 {
			t.Fatalf("unborn commit_files = (%+v, gaps=%+v), want empty with no gaps", files, gaps)
		}
	})

	// 2. Missing HEAD commit object: unreadable gap on both tables, never empty-complete.
	t.Run("missing_commit_object", func(t *testing.T) {
		dir := t.TempDir()
		runGitFixture(t, dir, "init", "-b", "main")
		runGitFixture(t, dir, "config", "user.email", "test@example.com")
		runGitFixture(t, dir, "config", "user.name", "Test")
		testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello\n"), 0o600))
		runGitFixture(t, dir, "add", "a.txt")
		runGitFixture(t, dir, "commit", "-m", "initial")
		sha := strings.TrimSpace(runGitFixture(t, dir, "rev-parse", "HEAD"))
		objPath := filepath.Join(dir, ".git", "objects", sha[:2], sha[2:])
		testutil.FailErr(t, "remove head commit object", os.Remove(objPath))

		r := gitrelations.NewReader(gitrelations.Config{RootID: "r-missing-obj", RootDir: dir})
		commits, gaps, err := r.Commits(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, "missing object commits", err)
		if len(commits) != 0 || len(gaps) == 0 || gaps[0].Reason != recordrelations.ReasonLedgerUnavailable {
			t.Fatalf("missing object commits = (%+v, gaps=%+v), want empty with ledger_unavailable gap", commits, gaps)
		}
		files, gaps, err := r.CommitFiles(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, "missing object commit_files", err)
		if len(files) != 0 || len(gaps) == 0 || gaps[0].Reason != recordrelations.ReasonLedgerUnavailable {
			t.Fatalf("missing object commit_files = (%+v, gaps=%+v), want empty with ledger_unavailable gap", files, gaps)
		}
	})

	// 3. Damaged branch ref file: unreadable gap on both tables, never empty-complete.
	t.Run("damaged_branch_file", func(t *testing.T) {
		dir := t.TempDir()
		runGitFixture(t, dir, "init", "-b", "main")
		runGitFixture(t, dir, "config", "user.email", "test@example.com")
		runGitFixture(t, dir, "config", "user.name", "Test")
		testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello\n"), 0o600))
		runGitFixture(t, dir, "add", "a.txt")
		runGitFixture(t, dir, "commit", "-m", "initial")
		refPath := filepath.Join(dir, ".git", "refs", "heads", "main")
		testutil.FailErr(t, "corrupt branch ref", os.WriteFile(refPath, []byte("not-a-valid-sha\n"), 0o600))

		r := gitrelations.NewReader(gitrelations.Config{RootID: "r-damaged-ref", RootDir: dir})
		commits, gaps, err := r.Commits(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, "damaged ref commits", err)
		if len(commits) != 0 || len(gaps) == 0 || gaps[0].Reason != recordrelations.ReasonLedgerUnavailable {
			t.Fatalf("damaged ref commits = (%+v, gaps=%+v), want empty with ledger_unavailable gap", commits, gaps)
		}
		files, gaps, err := r.CommitFiles(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, "damaged ref commit_files", err)
		if len(files) != 0 || len(gaps) == 0 || gaps[0].Reason != recordrelations.ReasonLedgerUnavailable {
			t.Fatalf("damaged ref commit_files = (%+v, gaps=%+v), want empty with ledger_unavailable gap", files, gaps)
		}
	})
}
