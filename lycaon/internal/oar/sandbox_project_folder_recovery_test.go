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

func runGitFixtureAllowFailure(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func runGitFixture(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := runGitFixtureAllowFailure(t, dir, args...)
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return out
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
		t.Fatalf("expected at least one git recovery command in delivered guidance: %q", fix)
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

func TestSandboxProjectFolderRefusedGuidancePreservesPopulatedEditsAndRecoversFreshClone(t *testing.T) {
	t.Run("populated repo lacking index preserves uncommitted user edits", func(t *testing.T) {
		repo := seedDisposableRepo(t)
		const userEdits = "uncommitted user edits that must survive\n"
		testutil.FailErr(t, "edit app.txt", os.WriteFile(filepath.Join(repo, "app.txt"), []byte(userEdits), 0o600))
		testutil.FailErr(t, "remove index", os.Remove(filepath.Join(repo, ".git", "index")))

		cmds := deliveredUnfinishedCloneGitCommands(t, repo)
		for _, args := range cmds {
			// A safe recovery command may exit non-zero when refusing to overwrite
			// already-present worktree files; it must never clobber user edits.
			_, _ = runGitFixtureAllowFailure(t, repo, args...)
		}

		got, err := os.ReadFile(filepath.Join(repo, "app.txt"))
		testutil.FailErr(t, "read app.txt after recovery", err)
		if string(got) != userEdits {
			t.Fatalf("delivered recovery guidance overwrote user edits: got %q, want %q", string(got), userEdits)
		}
	})

	t.Run("positive fresh clone materializes committed files", func(t *testing.T) {
		repo := seedDisposableRepo(t)
		// Simulate an interrupted fresh clone: HEAD and objects exist, index is absent,
		// and worktree has only the empty host-created .agents folder.
		testutil.FailErr(t, "remove app.txt", os.Remove(filepath.Join(repo, "app.txt")))
		testutil.FailErr(t, "remove .agents/skill.md", os.Remove(filepath.Join(repo, ".agents", "skill.md")))
		testutil.FailErr(t, "remove index", os.Remove(filepath.Join(repo, ".git", "index")))

		cmds := deliveredUnfinishedCloneGitCommands(t, repo)
		for _, args := range cmds {
			runGitFixture(t, repo, args...)
		}

		gotApp, err := os.ReadFile(filepath.Join(repo, "app.txt"))
		testutil.FailErr(t, "read app.txt after fresh clone recovery", err)
		if string(gotApp) != "committed v1\n" {
			t.Fatalf("app.txt = %q, want %q", string(gotApp), "committed v1\n")
		}
		gotSkill, err := os.ReadFile(filepath.Join(repo, ".agents", "skill.md"))
		testutil.FailErr(t, "read .agents/skill.md after fresh clone recovery", err)
		if string(gotSkill) != "committed skill\n" {
			t.Fatalf(".agents/skill.md = %q, want %q", string(gotSkill), "committed skill\n")
		}
		if _, err := os.Stat(filepath.Join(repo, ".git", "index")); err != nil {
			t.Fatalf("expected .git/index to be populated after recovery: %v", err)
		}
	})
}
