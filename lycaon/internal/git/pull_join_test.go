package git

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// divergedClone is a checkout whose main and upstream both changed shared.txt
// and each added a file of its own.
func divergedClone(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	origin, mine, theirs := filepath.Join(root, "origin.git"), filepath.Join(root, "mine"), filepath.Join(root, "theirs")
	gittest.Run(t, root, "init", "--bare", "--initial-branch=main", origin)
	commit := func(dir, own string) {
		testutil.FailErr(t, "write", os.WriteFile(filepath.Join(dir, "shared.txt"), []byte(own), 0o644))
		testutil.FailErr(t, "write", os.WriteFile(filepath.Join(dir, own), []byte(own), 0o644))
		gittest.CommitAll(t, dir, own)
	}
	gittest.Run(t, root, "clone", origin, mine)
	gittest.Run(t, mine, "checkout", "-B", "main")
	commit(mine, "base.txt")
	gittest.Run(t, mine, "push", "-u", "origin", "main")
	gittest.Run(t, root, "clone", origin, theirs)
	commit(theirs, "theirs.txt")
	gittest.Run(t, theirs, "push", "origin", "main")
	commit(mine, "mine.txt")
	return mine
}

func checkoutState(t *testing.T, dir string) string {
	t.Helper()
	return gittest.Run(t, dir, "rev-parse", "HEAD") + gittest.Run(t, dir, "ls-files", "--stage") + gittest.Run(t, dir, "status", "--porcelain")
}

// A person's pull that cannot finish leaves the checkout as it was and says
// what stopped it.
func TestAPullThatCannotFinishIsTakenBack(t *testing.T) {
	t.Parallel()
	for _, join := range []PullJoin{PullByMerge, PullByRebase} {
		for name, c := range map[string]struct {
			prepare  func(t *testing.T, dir string)
			conflict bool
			// open is the change the person had begun; it stays open.
			open string
		}{
			"conflict": {prepare: func(*testing.T, string) {}, conflict: true},
			"unfinished edit": {prepare: func(t *testing.T, dir string) {
				testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(dir, "shared.txt"), []byte("edited\n"), 0o644))
			}},
			"open merge": {open: "merge", prepare: func(t *testing.T, dir string) {
				gittest.Run(t, dir, "checkout", "-b", "side", "HEAD~1")
				testutil.FailErr(t, "write", os.WriteFile(filepath.Join(dir, "side.txt"), []byte("side\n"), 0o644))
				gittest.CommitAll(t, dir, "side")
				gittest.Run(t, dir, "checkout", "main")
				gittest.Run(t, dir, "merge", "--no-commit", "--no-ff", "side")
			}},
		} {
			t.Run(string(join)+" "+name, func(t *testing.T) {
				t.Parallel()
				dir := divergedClone(t)
				c.prepare(t, dir)
				before := checkoutState(t, dir)
				err := NewManager().PullRef(t.Context(), dir, PullRequest{Join: join})
				var conflict *MergeConflictError
				var failed *PullFailed
				switch {
				case errors.As(err, &conflict):
					if !c.conflict || !slices.Equal(conflict.Paths, []string{"shared.txt"}) {
						t.Fatalf("conflict in %v", conflict.Paths)
					}
				case errors.As(err, &failed):
					if c.conflict || failed.Reason == "" || strings.Contains(failed.Reason, "hint:") {
						t.Fatalf("reason %q", failed.Reason)
					}
				default:
					t.Fatalf("pull = %v, want it to stop", err)
				}
				if after := checkoutState(t, dir); after != before {
					t.Fatalf("the checkout changed:\n%s\nwant\n%s", after, before)
				}
				repo, _ := discoverRepo(dir)
				if open, err := operationInProgress(repo); err != nil || open != c.open {
					t.Fatalf("left %q open (%v), want %q", open, err, c.open)
				}
			})
		}
	}
}

// The person's own setting decides where the repository has none. Serial: it
// names the person's configuration for the process.
func TestAPullFollowsThePersonsOwnSetting(t *testing.T) {
	config := filepath.Join(t.TempDir(), "gitconfig")
	testutil.FailErr(t, "write", os.WriteFile(config, []byte("[pull]\n\trebase = true\n"), 0o600))
	t.Setenv("GIT_CONFIG_GLOBAL", config)
	dir := divergedClone(t)
	gittest.Run(t, dir, "reset", "--soft", "origin/main")
	gittest.Run(t, dir, "checkout", "HEAD", "--", "shared.txt")
	gittest.Run(t, dir, "commit", "-m", "mine")
	testutil.FailErr(t, "pull", NewManager().PullRef(t.Context(), dir, PullRequest{}))
	if parents := strings.Fields(gittest.Run(t, dir, "rev-list", "--parents", "-1", "HEAD")); len(parents) != 2 {
		t.Fatalf("the pull made a merge commit: %v", parents)
	}
	if ahead := strings.TrimSpace(gittest.Run(t, dir, "rev-list", "--count", "@{upstream}..HEAD")); ahead != "1" {
		t.Fatalf("%s commits on top of the upstream, want 1", ahead)
	}
}
