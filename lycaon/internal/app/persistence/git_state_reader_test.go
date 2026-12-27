package persistence

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestGitStateReaderReportsUnreadableOnCorruptBranchRef(t *testing.T) {
	t.Run("corrupt_empty_branch_ref_is_unreadable", func(t *testing.T) {
		root := t.TempDir()
		testutil.FailErr(t, "mkdir refs", os.MkdirAll(filepath.Join(root, ".git", "refs", "heads"), 0700))
		testutil.FailErr(t, "write HEAD", os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0600))
		testutil.FailErr(t, "write empty branch ref", os.WriteFile(filepath.Join(root, ".git", "refs", "heads", "main"), nil, 0600))

		state := (gitStateReader{}).HeadState(t.Context(), root)
		if state.Repo != gitstate.RepoUnreadable {
			t.Fatalf("HeadState = %+v, want RepoUnreadable for corrupt empty branch ref", state)
		}
	})

	t.Run("unborn_branch_stays_present_with_branch_name", func(t *testing.T) {
		root := t.TempDir()
		testutil.FailErr(t, "mkdir refs", os.MkdirAll(filepath.Join(root, ".git", "refs", "heads"), 0700))
		testutil.FailErr(t, "write HEAD", os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0600))

		state := (gitStateReader{}).HeadState(t.Context(), root)
		if state.Repo != gitstate.RepoPresent || state.HeadCommit != "" || state.HeadRef != "main" {
			t.Fatalf("HeadState = %+v, want RepoPresent with empty HeadCommit and HeadRef=main", state)
		}
	})
}
