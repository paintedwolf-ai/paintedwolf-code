package git

import (
	"errors"
	"fmt"
	"io/fs"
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

// checkoutState is everything a person could lose: the branch and commit, the
// index, and every file on disk, ignored ones included.
func checkoutState(t *testing.T, dir string) string {
	t.Helper()
	state := gittest.Run(t, dir, "rev-parse", "--abbrev-ref", "HEAD") + gittest.Run(t, dir, "rev-parse", "HEAD") +
		gittest.Run(t, dir, "ls-files", "--stage") + gittest.Run(t, dir, "status", "--porcelain", "--ignored")
	testutil.FailErr(t, "read the files", filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			if entry != nil && entry.Name() == ".git" {
				return fs.SkipDir
			}
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(path)
		state += fmt.Sprintf("%s %s %q\n", path, info.Mode(), raw)
		return err
	}))
	return state
}

// uncommittedWork is what a person can have in a checkout besides commits.
var uncommittedWork = map[string]func(t *testing.T, dir string){
	"nothing":            func(*testing.T, string) {},
	"an edit elsewhere":  func(t *testing.T, dir string) { putFile(t, dir, "mine.txt", "edited\n") },
	"an edit in the way": func(t *testing.T, dir string) { putFile(t, dir, "shared.txt", "edited\n") },
	"a staged edit": func(t *testing.T, dir string) {
		putFile(t, dir, "mine.txt", "staged\n")
		gittest.Run(t, dir, "add", "mine.txt")
		putFile(t, dir, "mine.txt", "edited after\n")
	},
	"a deleted file": func(t *testing.T, dir string) {
		testutil.FailErr(t, "remove", os.Remove(filepath.Join(dir, "base.txt")))
	},
	"a new file":            func(t *testing.T, dir string) { putFile(t, dir, "new.txt", "new\n") },
	"a new file in the way": func(t *testing.T, dir string) { putFile(t, dir, "theirs.txt", "my own\n") },
	"an ignored file in the way": func(t *testing.T, dir string) {
		putFile(t, dir, ".git/info/exclude", "theirs.txt\n")
		putFile(t, dir, "theirs.txt", "my own\n")
	},
	"an open merge": func(t *testing.T, dir string) {
		gittest.Run(t, dir, "checkout", "-b", "side", "HEAD~1")
		putFile(t, dir, "side.txt", "side\n")
		gittest.CommitAll(t, dir, "side")
		gittest.Run(t, dir, "checkout", "main")
		gittest.Run(t, dir, "merge", "--no-commit", "--no-ff", "side")
	},
}

func putFile(t *testing.T, dir, name, content string) {
	t.Helper()
	testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
}

// A person's pull that conflicts leaves the branch, the index and every file
// as they were, whatever was uncommitted, and says what stopped it.
func TestAPullThatConflictsLosesNoUncommittedWork(t *testing.T) {
	t.Parallel()
	for _, join := range []PullJoin{PullByMerge, PullByRebase} {
		for name, begin := range uncommittedWork {
			t.Run(string(join)+" with "+name, func(t *testing.T) {
				t.Parallel()
				dir := divergedClone(t)
				begin(t, dir)
				repo, err := discoverRepo(dir)
				testutil.FailErr(t, "discover", err)
				open, err := operationInProgress(repo)
				testutil.FailErr(t, "read the open change", err)
				before := checkoutState(t, dir)

				err = NewManager().PullRef(t.Context(), dir, PullRequest{Join: join})
				var conflict *MergeConflictError
				var failed *PullFailed
				var opErr *OperationError
				switch {
				case errors.As(err, &conflict):
					if !slices.Equal(conflict.Paths, []string{"shared.txt"}) {
						t.Fatalf("conflict in %v", conflict.Paths)
					}
				case errors.As(err, &failed):
					if name == "nothing" || name == "a new file" || failed.Reason == "" || strings.Contains(failed.Reason, "hint:") {
						t.Fatalf("reason %q", failed.Reason)
					}
				case errors.As(err, &opErr):
					if name != "an ignored file in the way" || opErr.Reason != ReasonIgnoredFilesInTheWay {
						t.Fatalf("operation error %v", opErr)
					}
				default:
					t.Fatalf("pull = %v, want it to stop", err)
				}
				if after := checkoutState(t, dir); after != before {
					t.Fatalf("the checkout changed:\n%s\nwant\n%s", after, before)
				}
				if still, err := operationInProgress(repo); err != nil || still != open {
					t.Fatalf("left %q open (%v), want %q", still, err, open)
				}
			})
		}
	}
}

// A file this side stopped tracking and keeps on disk does not stop a merge
// that leaves it alone.
func TestAMergingPullKeepsAFileThatIsNoLongerTracked(t *testing.T) {
	t.Parallel()
	dir := divergedClone(t)
	gittest.Run(t, dir, "reset", "--soft", "HEAD~1")
	gittest.Run(t, dir, "checkout", "HEAD", "--", "shared.txt")
	gittest.Run(t, dir, "rm", "--cached", "base.txt")
	putFile(t, dir, ".git/info/exclude", "base.txt\n")
	gittest.Run(t, dir, "commit", "-m", "keep base.txt to myself")
	putFile(t, dir, "base.txt", "my own\n")
	testutil.FailErr(t, "pull", NewManager().PullRef(t.Context(), dir, PullRequest{Join: PullByMerge}))
	kept, err := os.ReadFile(filepath.Join(dir, "base.txt"))
	if err != nil || string(kept) != "my own\n" {
		t.Fatalf("base.txt = %q, %v", kept, err)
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
