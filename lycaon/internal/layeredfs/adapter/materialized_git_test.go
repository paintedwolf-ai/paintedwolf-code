package adapter

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// projectWithPendingEdits is a repository with a submodule, a staged edit and an unstaged one.
func projectWithPendingEdits(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	sub, trunk := filepath.Join(base, "sub-origin"), filepath.Join(base, "trunk")
	write := func(dir, name, content string) {
		t.Helper()
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
	}
	for _, dir := range []string{sub, trunk} {
		testutil.FailErr(t, "create directory", os.MkdirAll(dir, 0o755))
		gittest.Init(t, dir)
	}
	write(sub, "lib.txt", "library\n")
	gittest.CommitAll(t, sub, "submodule commit")
	write(trunk, "staged.txt", "staged base\n")
	write(trunk, "unstaged.txt", "unstaged base\n")
	gittest.CommitAll(t, trunk, "first commit")
	gittest.Run(t, trunk, "-c", "protocol.file.allow=always", "submodule", "add", sub, "sub")
	gittest.CommitAll(t, trunk, "add submodule")
	gittest.Run(t, trunk, "repack", "-a", "-d")
	write(trunk, "staged.txt", "staged edit\n")
	gittest.Run(t, trunk, "add", "staged.txt")
	write(trunk, "unstaged.txt", "unstaged edit\n")
	return trunk
}

func adoptPreparedView(t *testing.T, mgr *privategit.Manager, view *PreparedView, trunk string) {
	t.Helper()
	var repos []privategit.SeededRepo
	for key, seeded := range view.SeededGitRepos {
		_, rel, _ := strings.Cut(key, ":")
		repos = append(repos, privategit.SeededRepo{RepoRel: rel, PrivateGitDir: seeded.PrivateMetaDir})
	}
	testutil.FailErr(t, "adopt view", mgr.AdoptMaterializedView(t.Context(), privategit.MaterializedViewBinding{
		ViewID: view.ViewID, WorkerID: "worker", RootID: "repo", TrunkDir: trunk,
		WorktreeDir: view.PrimaryWorkPath, Core: view.Core, Repos: repos,
	}))
	t.Cleanup(func() { _ = mgr.ReleaseView(view.ViewID) })
}

func TestMaterializedViewCarriesTheProjectsRepositoriesWithoutTouchingThem(t *testing.T) {
	t.Parallel()
	trunk := projectWithPendingEdits(t)
	projectState := func() string {
		return gittest.Run(t, trunk, "for-each-ref") + gittest.Run(t, trunk, "status", "--porcelain") +
			gittest.Run(t, trunk, "count-objects", "-v") + gittest.Run(t, trunk, "stash", "list")
	}
	before := projectState()
	mgr, err := privategit.NewManager(privategit.ManagerConfig{BackingDir: filepath.Join(t.TempDir(), "private-git")})
	testutil.FailErr(t, "new private Git manager", err)
	runtimeDir := t.TempDir()
	adp := NewEagerCopyAdapter()
	view, err := adp.Prepare(t.Context(), PrepareRequest{
		ViewID: "materialized", RuntimeDir: runtimeDir,
		Grants: []RootGrant{{RootID: "repo", Label: "repo", SourcePath: trunk, IsPrimary: true}},
	})
	testutil.FailErr(t, "prepare", err)
	t.Cleanup(func() { _, _ = adp.Release(context.Background(), view.ViewID) })
	adoptPreparedView(t, mgr, view, trunk)
	executor := privategit.NewGitExecutor(mgr, view.ViewID)
	git := func(repo string, args ...string) string {
		t.Helper()
		out, err := executor.Run(t.Context(), repo, args...)
		testutil.FailErr(t, "git "+strings.Join(args, " "), err)
		return out
	}

	if status := git(".", "status", "--porcelain"); !strings.Contains(status, "M  staged.txt") || !strings.Contains(status, " M unstaged.txt") {
		t.Fatalf("status lost the difference between staged and unstaged edits:\n%s", status)
	}
	changes, err := view.Core.EnumerateChanges(true)
	testutil.FailErr(t, "enumerate changes", err)
	if len(changes) != 0 {
		t.Fatalf("reading the status authored changes: %+v", changes)
	}
	alternates, err := os.ReadFile(filepath.Join(view.PrimaryWorkPath, ".git", "objects", "info", "alternates"))
	testutil.FailErr(t, "read alternates", err)
	if got := strings.TrimSpace(string(alternates)); got != RetainedGitObjectsDir(runtimeDir) {
		t.Fatalf("alternates = %q, want only the retained store", got)
	}
	if log := git("sub", "log", "--oneline"); !strings.Contains(log, "submodule commit") {
		t.Fatalf("submodule history = %q", log)
	}

	gittest.Run(t, view.PrimaryWorkPath, "commit", "-m", "worker commit")
	gittest.Run(t, view.PrimaryWorkPath, "stash", "push")
	afterPush, err := os.ReadFile(filepath.Join(view.PrimaryWorkPath, "unstaged.txt"))
	testutil.FailErr(t, "read unstaged.txt after stash push", err)
	if string(afterPush) != "unstaged base\n" {
		t.Fatalf("unstaged.txt after stash push = %q, want %q", string(afterPush), "unstaged base\n")
	}
	gittest.Run(t, view.PrimaryWorkPath, "stash", "pop")
	afterPop, err := os.ReadFile(filepath.Join(view.PrimaryWorkPath, "unstaged.txt"))
	testutil.FailErr(t, "read unstaged.txt after stash pop", err)
	if string(afterPop) != "unstaged edit\n" {
		t.Fatalf("unstaged.txt after stash pop = %q, want %q", string(afterPop), "unstaged edit\n")
	}
	git(".", "revert", "--no-edit", "HEAD")
	reverted, err := os.ReadFile(filepath.Join(view.PrimaryWorkPath, "staged.txt"))
	testutil.FailErr(t, "read reverted file", err)
	if string(reverted) != "staged base\n" {
		t.Fatalf("reverted staged.txt = %q", reverted)
	}
	if after := projectState(); after != before {
		t.Fatalf("the project's repository changed:\nbefore %s\nafter %s", before, after)
	}
}
