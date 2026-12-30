//go:build darwin || linux

package recovery_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// Each first command gets a fresh mount. A preceding status can update
// index stat information and conceal what another command sees.
func TestFirstGitCommandOnMountedIndex(t *testing.T) {
	testutil.SkipIfShort(t, "requires a fresh kernel mount for each command")
	for _, operation := range []string{"status", "diff", "quiet", "diff-files", "commit", "stash", "merge"} {
		t.Run(operation, func(t *testing.T) {
			base := t.TempDir()
			trunk := filepath.Join(base, "project")
			testutil.FailErr(t, "project", os.Mkdir(trunk, 0o700))
			writeFile(t, filepath.Join(trunk, "tracked"), "original\n")
			gittest.InitCommit(t, trunk, "base")
			gittest.Run(t, trunk, "checkout", "-b", "topic")
			writeFile(t, filepath.Join(trunk, "tracked"), "merged\n")
			gittest.CommitAll(t, trunk, "topic")
			gittest.Run(t, trunk, "checkout", "-")
			mgr, err := privategit.NewManager(privategit.ManagerConfig{BackingDir: filepath.Join(base, "git")})
			testutil.FailErr(t, "manager", err)
			host := newMountedWorkflowHost()
			views := watchMountedViews(t, host.adapter)
			view, err := host.adapter.Prepare(t.Context(), host.prepareRequest(base, trunk, "first", mgr))
			testutil.FailErr(t, "prepare mount", err)
			views.track(t, view)
			testutil.FailErr(t, "bind", host.adapter.BindPrivateGit("first", "worker-first", mgr))
			dir, finish, managed, err := privategit.PrepareViewGitOperation(gitexec.AgentEntry(t.Context()), trunk, "worker-first")
			testutil.FailErr(t, "open repository", err)
			if !managed || dir != view.PrimaryWorkPath {
				t.Fatalf("unexpected worktree %q", dir)
			}
			checkFirstMountedCommand(t, dir, operation)
			testutil.FailErr(t, "retain", finish())
			if got := gittest.Run(t, trunk, "show", "HEAD:tracked"); got != "original\n" {
				t.Fatalf("source changed: %q", got)
			}
		})
	}
}

func checkFirstMountedCommand(t *testing.T, dir, operation string) {
	t.Helper()
	run := func(args ...string) string { return gittest.Run(t, dir, args...) }
	path := filepath.Join(dir, "tracked")
	var got, want string
	switch operation {
	case "status":
		got = run("status", "--porcelain")
	case "diff":
		got = run("diff")
	case "quiet":
		got = run("diff", "--quiet")
	case "diff-files":
		got = run("diff-files", "--name-only")
	case "commit":
		writeFile(t, path, "revision\n")
		run("commit", "-am", "change")
		got, want = run("show", "HEAD:tracked"), "revision"
	case "stash":
		writeFile(t, path, "revision\n")
		run("stash", "push")
		got, want = run("show", "stash:tracked"), "revision"
	case "merge":
		run("merge", "--ff-only", "topic")
		body, err := os.ReadFile(path)
		testutil.FailErr(t, "merged file", err)
		got, want = string(body), "merged"
	}
	if strings.TrimSpace(got) != want {
		t.Fatalf("first %s returned %q, want %q", operation, got, want)
	}
}
