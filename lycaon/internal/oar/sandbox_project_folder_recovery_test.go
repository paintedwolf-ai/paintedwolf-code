package oar

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
)

var backtickGitCommandRe = regexp.MustCompile("`(git [^`]+)`")

func cleanGitEnv() []string {
	base := os.Environ()
	env := make([]string, 0, len(base)+7)
	for _, kv := range base {
		if strings.HasPrefix(kv, "GIT_") {
			continue
		}
		env = append(env, kv)
	}
	return append(env,
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
}

func runGitFixture(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = cleanGitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return string(out)
}

func seedDisposableRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGitFixture(t, dir, "init", "-b", "main")
	testutil.FailErr(t, "write app.txt", os.WriteFile(filepath.Join(dir, "app.txt"), []byte("committed v1\n"), 0o600))
	testutil.FailErr(t, "mkdir .agents", os.MkdirAll(filepath.Join(dir, ".agents"), 0o755))
	testutil.FailErr(t, "write skill.md", os.WriteFile(filepath.Join(dir, ".agents", "skill.md"), []byte("committed skill\n"), 0o600))
	runGitFixture(t, dir, "add", "app.txt", ".agents/skill.md")
	runGitFixture(t, dir, "commit", "-m", "initial commit")
	return dir
}

func deliveredUnfinishedCloneGitCommands(t *testing.T, repoDir string) [][]string {
	t.Helper()
	rs := loadStockRules(t)
	l, err := NewLoader(schemaDir(t))
	testutil.FailErr(t, "loader", err)
	p := NewGuardPipeline(rs, l, NewCounterStore())
	p.EnableAnchor(AnchorToolPost)

	gc := NewGuardContext()
	gc.Invocation.Tool = "command"
	gc.Execution.ConfineApplied = true
	gc.Execution.FailedStages = []string{"git clone fixture"}
	gc.Execution.RefusedFailedCommands = gc.Execution.FailedStages
	gc.Refusals.MadeProjectFolders = []string{filepath.Join(repoDir, ".agents")}
	gc.Refusals.UnfinishedClones = []string{repoDir}

	res, err := p.Evaluate(t.Context(), StagePostTool, gc)
	testutil.FailErr(t, "evaluate SANDBOX_PROJECT_FOLDER_REFUSED", err)

	if res.Decision == nil || res.Decision.Code != policycode.SandboxProjectFolderRefused {
		t.Fatalf("expected SANDBOX_PROJECT_FOLDER_REFUSED decision, got %#v", res.Decision)
	}
	fix := res.Decision.Copy["fix"]
	if fix == "" {
		t.Fatalf("expected non-empty fix guidance on decision=%#v", res.Decision)
	}
	matches := backtickGitCommandRe.FindAllStringSubmatch(fix, -1)
	if len(matches) == 0 {
		t.Fatalf("expected at least one non-destructive git inspection command in delivered guidance: %q", fix)
	}
	cmds := make([][]string, 0, len(matches))
	for _, m := range matches {
		fields := strings.Fields(m[1])
		if len(fields) < 2 || fields[0] != "git" {
			t.Fatalf("unexpected git command %q in delivered guidance", m[1])
		}
		cmds = append(cmds, fields[1:])
	}
	return cmds
}

func TestSandboxProjectFolderRefusedGuidancePreservesEditsAndStagedState(t *testing.T) {
	// Prove fixture isolation against inherited GIT_DIR, GIT_WORK_TREE, and GIT_INDEX_FILE.
	sentinelRoot := t.TempDir()
	sentinelGitDir := filepath.Join(sentinelRoot, "sentinel.git")
	sentinelWorkTree := filepath.Join(sentinelRoot, "sentinel-worktree")
	sentinelIndex := filepath.Join(sentinelRoot, "sentinel.index")
	t.Setenv("GIT_DIR", sentinelGitDir)
	t.Setenv("GIT_WORK_TREE", sentinelWorkTree)
	t.Setenv("GIT_INDEX_FILE", sentinelIndex)

	t.Run("delayed staged-only edits survive even when working copy is removed", func(t *testing.T) {
		repo := seedDisposableRepo(t)
		// Initial state when the warning fires: no index, empty worktree except .agents.
		testutil.FailErr(t, "remove app.txt", os.Remove(filepath.Join(repo, "app.txt")))
		testutil.FailErr(t, "remove .agents/skill.md", os.Remove(filepath.Join(repo, ".agents", "skill.md")))
		testutil.FailErr(t, "remove index", os.Remove(filepath.Join(repo, ".git", "index")))

		cmds := deliveredUnfinishedCloneGitCommands(t, repo)

		// After the warning fires and before recovery runs, the user stages new bytes
		// and removes the working-tree copy so the edit lives only in the index.
		const stagedOnly = "staged-only edit after warning\n"
		testutil.FailErr(t, "write staged app.txt", os.WriteFile(filepath.Join(repo, "app.txt"), []byte(stagedOnly), 0o600))
		runGitFixture(t, repo, "add", "app.txt")
		testutil.FailErr(t, "remove working copy after staging", os.Remove(filepath.Join(repo, "app.txt")))

		for _, args := range cmds {
			runGitFixture(t, repo, args...)
		}

		// Delivered guidance must succeed as inspection and never replace the index or overwrite staged-only bytes.
		gotStaged := runGitFixture(t, repo, "show", ":app.txt")
		if gotStaged != stagedOnly {
			t.Fatalf("delivered guidance replaced staged-only index content: got %q, want %q", gotStaged, stagedOnly)
		}
		if _, err := os.Stat(filepath.Join(repo, "app.txt")); !os.IsNotExist(err) {
			t.Fatalf("delivered guidance unexpectedly materialized working copy over removed staged-only path: err=%v", err)
		}
	})

	t.Run("populated repo lacking index preserves uncommitted working-tree edits", func(t *testing.T) {
		repo := seedDisposableRepo(t)
		const userEdits = "uncommitted user edits that must survive\n"
		testutil.FailErr(t, "edit app.txt", os.WriteFile(filepath.Join(repo, "app.txt"), []byte(userEdits), 0o600))
		testutil.FailErr(t, "remove index", os.Remove(filepath.Join(repo, ".git", "index")))

		cmds := deliveredUnfinishedCloneGitCommands(t, repo)
		for _, args := range cmds {
			runGitFixture(t, repo, args...)
		}

		got, err := os.ReadFile(filepath.Join(repo, "app.txt"))
		testutil.FailErr(t, "read app.txt after recovery", err)
		if string(got) != userEdits {
			t.Fatalf("delivered guidance overwrote user edits: got %q, want %q", string(got), userEdits)
		}
		if _, err := os.Stat(filepath.Join(repo, ".git", "index")); !os.IsNotExist(err) {
			t.Fatalf("delivered guidance unexpectedly replaced absent index: err=%v", err)
		}
	})

	t.Run("positive fresh clone accepts delivered inspection guidance without destructive writes", func(t *testing.T) {
		repo := seedDisposableRepo(t)
		testutil.FailErr(t, "remove app.txt", os.Remove(filepath.Join(repo, "app.txt")))
		testutil.FailErr(t, "remove .agents/skill.md", os.Remove(filepath.Join(repo, ".agents", "skill.md")))
		testutil.FailErr(t, "remove index", os.Remove(filepath.Join(repo, ".git", "index")))

		cmds := deliveredUnfinishedCloneGitCommands(t, repo)
		for _, args := range cmds {
			runGitFixture(t, repo, args...)
		}
		if _, err := os.Stat(filepath.Join(repo, ".git", "index")); !os.IsNotExist(err) {
			t.Fatalf("inspection guidance should not implicitly replace index on its own: err=%v", err)
		}
	})

	for _, sentinel := range []string{sentinelGitDir, sentinelWorkTree, sentinelIndex} {
		if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
			t.Fatalf("git fixture escaped to sentinel path %s (err=%v)", sentinel, err)
		}
	}
}
