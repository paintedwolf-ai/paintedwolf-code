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
			testutil.FailErr(t, "declare line endings", os.WriteFile(filepath.Join(trunk, ".gitattributes"), []byte("lines text eol=crlf\n"), 0o644))
			testutil.FailErr(t, "write checkout lines", os.WriteFile(filepath.Join(trunk, "lines"), []byte("first\r\nsecond\r\n"), 0o644))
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
				if normalized := git(dir, "show", ":lines"); normalized != "first\nsecond\n" {
					t.Fatalf("normalized lines = %q", normalized)
				}
				staged := git(dir, "show", ":file")
				actual, err := os.ReadFile(filepath.Join(dir, "file"))
				testutil.FailErr(t, "read worktree", err)
				if status := git(dir, "--no-optional-locks", "status", "--porcelain"); staged != "next" || string(actual) != "edit" || status != "MM file\n" {
					t.Fatalf("index %q, worktree %q, status %q", staged, actual, status)
				}
			}
			check(trunk)
			cfg := privategit.ManagerConfig{BackingDir: t.TempDir()}
			mgr, err := privategit.NewManager(cfg)
			testutil.FailErr(t, "create private Git manager", err)
			adapter := NewEagerCopyAdapter()
			view, err := adapter.Prepare(t.Context(), PrepareRequest{
				ViewID: "copy-" + engine, RuntimeDir: t.TempDir(),
				Grants: []RootGrant{{RootID: "repo", Label: "repo", SourcePath: trunk, IsPrimary: true}},
			})
			testutil.FailErr(t, "prepare copy", err)
			defer func() { _, _ = adapter.Release(t.Context(), view.ViewID) }()
			seed := view.SeededGitRepos["repo:."]
			copied, err := os.Stat(filepath.Join(seed.PrivateMetaDir, "index"))
			testutil.FailErr(t, "stat copied index", err)
			if !copied.ModTime().Equal(later) {
				t.Fatalf("copied index time = %v, source = %v", copied.ModTime(), later)
			}
			testutil.FailErr(t, "adopt copy", mgr.AdoptMaterializedView(t.Context(), privategit.MaterializedViewBinding{
				ViewID: view.ViewID, WorkerID: "worker", RootID: "repo", TrunkDir: trunk,
				WorktreeDir: view.PrimaryWorkPath, Core: view.Core,
				Repos: []privategit.SeededRepo{{RepoRel: ".", PrivateGitDir: seed.PrivateMetaDir}},
			}))
			defer func() { _ = mgr.ReleaseView(view.ViewID) }()
			root := view.PrimaryWorkPath
			check(root)
			reopened := reopenCopiedIndex(t, mgr, cfg, view.ViewID, trunk, root)
			check(root)
			testutil.FailErr(t, "stage worker version", os.WriteFile(filepath.Join(root, "file"), []byte("work"), 0o644))
			git(root, "add", "file")
			target := filepath.Join(root, "file")
			testutil.FailErr(t, "write worker edit", os.WriteFile(target, []byte("more"), 0o644))
			if staged, status := git(root, "show", ":file"), git(root, "status", "--porcelain"); staged != "work" || status != "MM file\n" {
				t.Fatalf("worker staged %q, status %q", staged, status)
			}
			testutil.FailErr(t, "remove optional config", os.Remove(filepath.Join(root, ".git", "config")))
			reopenCopiedIndex(t, reopened, cfg, view.ViewID, trunk, root)
			if status := git(root, "status", "--porcelain"); status != "MM file\n" {
				t.Fatalf("status after reopening without config = %q", status)
			}
			check(trunk)
		})
	}
}

func reopenCopiedIndex(t *testing.T, mgr *privategit.Manager, cfg privategit.ManagerConfig, viewID, trunk, root string) *privategit.Manager {
	t.Helper()
	installed, err := mgr.MaterializedReposOf(viewID)
	testutil.FailErr(t, "read installed repositories", err)
	testutil.FailErr(t, "close first view", mgr.ReleaseView(viewID))
	read := func(name string) string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(root, ".git", name))
		testutil.FailErr(t, "read "+name, err)
		return string(raw)
	}
	index, head := read("index"), read("HEAD")
	reopened, err := privategit.NewManager(cfg)
	testutil.FailErr(t, "restart Git manager", err)
	testutil.FailErr(t, "reopen existing copy", reopened.AdoptMaterializedView(t.Context(), privategit.MaterializedViewBinding{
		ViewID: viewID, WorkerID: "worker", RootID: "repo", TrunkDir: trunk, WorktreeDir: root, Installed: installed,
	}))
	t.Cleanup(func() { _ = reopened.ReleaseView(viewID) })
	if read("index") != index || read("HEAD") != head {
		t.Fatal("reopening changed the staged index or HEAD")
	}
	return reopened
}

func TestCopiedSplitIndexKeepsTheStagedBlob(t *testing.T) {
	trunk := t.TempDir()
	file := filepath.Join(trunk, "file")
	testutil.FailErr(t, "write original", os.WriteFile(file, []byte("base"), 0o644))
	gittest.InitCommit(t, trunk, "base")
	testutil.FailErr(t, "write staged version", os.WriteFile(file, []byte("next"), 0o644))
	gittest.Run(t, trunk, "add", "file")
	gittest.Run(t, trunk, "update-index", "--split-index")
	testutil.FailErr(t, "write replacement", os.WriteFile(file, []byte("edit"), 0o644))
	gitDir := filepath.Join(trunk, ".git")
	stage := filepath.Join(t.TempDir(), ".git")
	testutil.FailErr(t, "create stage", os.Mkdir(stage, 0o700))
	_, err := surveyedGitSource(t, gitDir).populate(t.Context(), stage)
	testutil.FailErr(t, "copy split index", err)
	if got, want := gittest.Run(t, filepath.Dir(stage), "ls-files", "--stage"), gittest.Run(t, trunk, "ls-files", "--stage"); got != want {
		t.Fatalf("staged entries in copy = %q, source = %q", got, want)
	}
}
