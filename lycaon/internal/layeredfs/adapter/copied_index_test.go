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
func TestFullRefreshBeforeLightStatus(t *testing.T) {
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
			testutil.FailErr(t, "adopt copy", mgr.AdoptMaterializedView(t.Context(), privategit.MaterializedViewBinding{
				ViewID: view.ViewID, WorkerID: "worker", RootID: "repo", TrunkDir: trunk,
				WorktreeDir: view.PrimaryWorkPath, Core: view.Core,
				Repos: []privategit.SeededRepo{{RepoRel: ".", PrivateGitDir: seed.PrivateMetaDir}},
			}))
			defer func() { _ = mgr.ReleaseView(view.ViewID) }()
			root := view.PrimaryWorkPath
			privateIndex := filepath.Join(root, ".git", "index")
			full := []string{"-c","core.checkStat=default","-c","core.trustctime=true"}
			status := func(stage string) {
				st, err := os.Stat(privateIndex)
				testutil.FailErr(t, "stat index", err)
				light := git(root, "--no-optional-locks", "status", "--porcelain")
				normal := git(root, append(full, "--no-optional-locks", "status", "--porcelain")...)
				t.Logf("%s index=%d light=%q full=%q stat=%s", stage, st.ModTime().UnixNano(), light, normal, git(root,"ls-files","--debug","file"))
				if normal != "MM file\n" { t.Fatalf("full status %q", normal) }
				if stage!="before" && light!=normal { t.Errorf("%s light status %q misses uncommitted work",stage,light) }
			}
			status("before")
			testutil.FailErr(t, "restore copied time", os.Chtimes(privateIndex, later, later))
			git(root, append(full, "update-index", "-q", "--refresh")...)
			status("refreshed")
			testutil.FailErr(t, "restore index time", os.Chtimes(privateIndex, later, later))
			status("restored")
			reopened := reopenCopiedIndex(t, mgr, cfg, view.ViewID, trunk, root)
			status("reopened")
			target := filepath.Join(root, "file")
			testutil.FailErr(t, "stage worker version", os.WriteFile(target, []byte("work"), 0o644))
			git(root, "add", "file")
			stampOf:=func(path string)time.Time{
				f,err:=os.Stat(path)
				testutil.FailErr(t,"stat",err)
				return f.ModTime()
			}
			before := stampOf(target)
			indexAt := stampOf(privateIndex)
			testutil.FailErr(t, "write worker edit", os.WriteFile(target, []byte("more"), 0o644))
			after := stampOf(target)
			t.Logf("worker before=%d index=%d after=%d sameSecond=%v",before.UnixNano(), indexAt.UnixNano(), after.UnixNano(), before.Unix()==after.Unix())
			status("worker")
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
	installed := mgr.MaterializedReposOf(viewID)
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
