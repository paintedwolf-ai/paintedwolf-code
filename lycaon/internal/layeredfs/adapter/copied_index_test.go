package adapter

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// The source index is newer than the edit. Git cannot rely on its
// same-second index safeguard to catch a stale entry in the copy.
func TestCopiedIndexPreservesBothVersionsOfAFile(t *testing.T) {
	for _, engine := range []string{"system", "bundled"} {
		t.Run(engine, func(t *testing.T) {
			trunk := t.TempDir()
			git := func(dir string, args ...string) string {
				t.Helper()
				if engine == "bundled" {
					return gittest.Run(t, dir, args...)
				}
				cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
				cmd.Env = []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull}
				out, err := cmd.CombinedOutput()
				testutil.FailErr(t, "run system Git "+strings.Join(args, " "), err)
				return string(out)
			}
			stamp := time.Unix(1700000000, 0)
			write := func(text string, offset time.Duration) {
				t.Helper()
				path := filepath.Join(trunk, "file")
				testutil.FailErr(t, "write version", os.WriteFile(path, []byte(text), 0o644))
				at := stamp.Add(offset)
				testutil.FailErr(t, "set version time", os.Chtimes(path, at, at))
			}
			write("initial", 0)
			gittest.InitCommit(t, trunk, "base")
			write("next", time.Second/4)
			git(trunk, "add", "file")
			file := filepath.Join(trunk, "file")
			testutil.FailErr(t, "move staged file aside", os.Rename(file, file+".old"))
			write("edit", time.Second/2)
			testutil.FailErr(t, "remove old file", os.Remove(file+".old"))
			index := filepath.Join(trunk, ".git", "index")
			later := stamp.Add(time.Second)
			testutil.FailErr(t, "set index time", os.Chtimes(index, later, later))
			check := func(dir string) {
				t.Helper()
				staged := git(dir, "show", ":file")
				actual, err := os.ReadFile(filepath.Join(dir, "file"))
				testutil.FailErr(t, "read worktree", err)
				if status := git(dir, "--no-optional-locks", "status", "--porcelain"); staged != "next" || string(actual) != "edit" || status != "MM file\n" {
					t.Fatalf("index %q, worktree %q, status %q", staged, actual, status)
				}
			}
			check(trunk)
			mgr, err := privategit.NewManager(privategit.ManagerConfig{BackingDir: t.TempDir()})
			testutil.FailErr(t, "create private Git manager", err)
			adapter := NewEagerCopyAdapter()
			view, err := adapter.Prepare(t.Context(), PrepareRequest{
				ViewID: "copy-" + engine, RuntimeDir: t.TempDir(),
				Grants: []RootGrant{{RootID: "repo", Label: "repo", SourcePath: trunk, IsPrimary: true}},
			})
			testutil.FailErr(t, "prepare copy", err)
			defer func() { _, _ = adapter.Release(t.Context(), view.ViewID) }()
			seed := view.SeededGitRepos["repo:."]
			testutil.FailErr(t, "adopt copy", mgr.AdoptMaterializedView(t.Context(), privategit.MaterializedViewBinding{
				ViewID: view.ViewID, WorkerID: "worker", RootID: "repo", TrunkDir: trunk,
				WorktreeDir: view.PrimaryWorkPath, Core: view.Core,
				Repos: []privategit.SeededRepo{{RepoRel: ".", PrivateGitDir: seed.PrivateMetaDir}},
			}))
			defer func() { _ = mgr.ReleaseView(view.ViewID) }()
			check(view.PrimaryWorkPath)
			check(trunk)
		})
	}
}
