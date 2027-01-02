package git

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	lyexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/testutil"
)

func initGitRepo(t *testing.T, dir string) {
	t.Helper()
	CloneFixtureInto(t, "empty-configured", dir, func(seed string) {
		initCmd := exec.CommandContext(context.Background(), "git", "init", seed)
		initCmd.Env = SeedGitEnv()
		if out, err := initCmd.CombinedOutput(); err != nil {
			t.Fatalf("git init: %v %s", err, out)
		}
		config := func(key, val string) {
			cmd := exec.CommandContext(context.Background(), "git", "-C", seed, "config", key, val)
			cmd.Env = SeedGitEnv()
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git config %s: %v %s", key, err, out)
			}
		}
		config("user.email", "test@example.com")
		config("user.name", "Test")
	})
}

func TestGitManagerShowAndRef(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	initGitRepo(t, dir)
	path := filepath.Join(dir, "README.md")
	testutil.FailErr(t, "write README", os.WriteFile(path, []byte("hello\n"), 0o644))
	gitCmd := func(args ...string) {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = lyexec.InheritedEnviron()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	gitCmd("add", "README.md")
	gitCmd("commit", "-m", "init")

	mgr := NewManager()
	show, err := mgr.Show(ctx, dir, GitShowOpts{Path: "README.md"})
	testutil.FailErr(t, "Show blob", err)
	if show.Kind != "blob" || !strings.Contains(show.Content, "hello") {
		t.Fatalf("show = %#v", show)
	}

	refs, err := mgr.RevParse(ctx, dir, []string{"HEAD"})
	testutil.FailErr(t, "RevParse", err)
	if len(refs) != 1 || refs[0].SHA == "" {
		t.Fatalf("refs = %#v", refs)
	}
}

func TestGitManagerBlame(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	initGitRepo(t, dir)
	path := filepath.Join(dir, "src.go")
	gitCmd := func(extraEnv []string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(lyexec.InheritedEnviron(), extraEnv...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	// Commit 1 owns two separate blocks (lines 1 and 3) and uses a subject
	// ("release 42") that previously tricked the header parser into reading
	// "summary" as a commit hash at line 42.
	testutil.FailErr(t, "write src v1", os.WriteFile(path, []byte("line1\nline2\nline3\n"), 0o644))
	gitCmd(nil, "add", "src.go")
	gitCmd([]string{
		"GIT_AUTHOR_NAME=Alice", "GIT_AUTHOR_EMAIL=alice@example.com", "GIT_AUTHOR_DATE=1700000100 +0000",
		"GIT_COMMITTER_NAME=Alice", "GIT_COMMITTER_EMAIL=alice@example.com", "GIT_COMMITTER_DATE=1700000100 +0000",
	}, "commit", "-m", "release 42")
	commit1 := gitCmd(nil, "rev-parse", "HEAD")

	testutil.FailErr(t, "write src v2", os.WriteFile(path, []byte("line1\nmiddle\nline3\n"), 0o644))
	gitCmd(nil, "add", "src.go")
	gitCmd([]string{
		"GIT_AUTHOR_NAME=Bob", "GIT_AUTHOR_EMAIL=bob@example.com", "GIT_AUTHOR_DATE=1700000200 +0000",
		"GIT_COMMITTER_NAME=Bob", "GIT_COMMITTER_EMAIL=bob@example.com", "GIT_COMMITTER_DATE=1700000200 +0000",
	}, "commit", "-m", "edit middle")
	commit2 := gitCmd(nil, "rev-parse", "HEAD")

	mgr := NewManager()
	lines, err := mgr.Blame(ctx, dir, GitBlameOpts{Path: "src.go"})
	testutil.FailErr(t, "Blame", err)
	want := []struct {
		line    int
		commit  string
		author  string
		unixSec int64
		content string
	}{
		{1, commit1, "Alice", 1700000100, "line1"},
		{2, commit2, "Bob", 1700000200, "middle"},
		{3, commit1, "Alice", 1700000100, "line3"},
	}
	if len(lines) != len(want) {
		t.Fatalf("blame lines = %d (%+v), want %d", len(lines), lines, len(want))
	}
	for i, w := range want {
		got := lines[i]
		if got.Line != w.line || got.Commit != w.commit || got.Author != w.author || got.Date.Unix() != w.unixSec || got.Content != w.content {
			t.Errorf("line[%d] = %+v, want line=%d commit=%s author=%s unix=%d content=%q",
				i, got, w.line, w.commit, w.author, w.unixSec, w.content)
		}
	}
}

func TestGitManagerDiffStagedAndRestore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	initGitRepo(t, dir)
	path := filepath.Join(dir, "file.txt")
	testutil.FailErr(t, "write file", os.WriteFile(path, []byte("v1\n"), 0o644))
	gitCmd := func(args ...string) {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = lyexec.InheritedEnviron()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	gitCmd("add", "file.txt")
	gitCmd("commit", "-m", "init")
	testutil.FailErr(t, "modify file", os.WriteFile(path, []byte("v2\n"), 0o644))
	gitCmd("add", "file.txt")

	mgr := NewManager()
	diff, err := mgr.Diff(ctx, dir, GitDiffOpts{Staged: true})
	testutil.FailErr(t, "Diff staged", err)
	if !strings.Contains(diff, "v2") {
		t.Fatalf("staged diff = %q", diff)
	}

	testutil.FailErr(t, "modify worktree", os.WriteFile(path, []byte("v3\n"), 0o644))
	_, err = mgr.Restore(ctx, dir, GitRestoreOpts{
		Paths: []string{"file.txt"}, Source: "HEAD", Staged: true, Worktree: true,
	})
	testutil.FailErr(t, "Restore", err)
	data, err := os.ReadFile(path)
	testutil.FailErr(t, "read restored", err)
	if string(data) != "v1\n" {
		t.Fatalf("restored content = %q", string(data))
	}
}

func TestGitManagerRestoreDefaultsToWorktreeFromIndex(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	initGitRepo(t, dir)
	path := filepath.Join(dir, "file.txt")
	testutil.FailErr(t, "write original", os.WriteFile(path, []byte("v1\n"), 0o644))
	gitCmd := func(args ...string) {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = lyexec.InheritedEnviron()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	gitCmd("add", "file.txt")
	gitCmd("commit", "-m", "init")
	testutil.FailErr(t, "write staged version", os.WriteFile(path, []byte("v2\n"), 0o644))
	gitCmd("add", "file.txt")
	testutil.FailErr(t, "write worktree version", os.WriteFile(path, []byte("v3\n"), 0o644))

	mgr := NewManager()
	_, err := mgr.Restore(ctx, dir, GitRestoreOpts{Paths: []string{"file.txt"}})
	testutil.FailErr(t, "restore worktree", err)
	data, err := os.ReadFile(path)
	testutil.FailErr(t, "read worktree restore", err)
	if string(data) != "v2\n" {
		t.Fatalf("worktree content = %q, want staged content", data)
	}
	staged, err := mgr.Diff(ctx, dir, GitDiffOpts{Staged: true})
	testutil.FailErr(t, "read staged diff", err)
	if !strings.Contains(staged, "+v2") {
		t.Fatalf("default restore changed the index: %q", staged)
	}
}

func TestGitManagerBranches(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	initGitRepo(t, dir)
	path := filepath.Join(dir, "README.md")
	testutil.FailErr(t, "write README", os.WriteFile(path, []byte("x\n"), 0o644))
	gitCmd := func(args ...string) {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = lyexec.InheritedEnviron()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	gitCmd("add", "README.md")
	gitCmd("commit", "-m", "init")
	mgr := NewManager()
	branches, err := mgr.Branches(ctx, dir, 10)
	testutil.FailErr(t, "Branches", err)
	if len(branches) == 0 {
		t.Fatal("expected default branch")
	}
}

func TestGitManagerShowStat(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	initGitRepo(t, dir)
	path := filepath.Join(dir, "README.md")
	testutil.FailErr(t, "write README", os.WriteFile(path, []byte("hello\n"), 0o644))
	gitCmd := func(args ...string) {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = lyexec.InheritedEnviron()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	gitCmd("add", "README.md")
	gitCmd("commit", "-m", "init")

	mgr := NewManager()
	show, err := mgr.Show(ctx, dir, GitShowOpts{Stat: true})
	testutil.FailErr(t, "Show stat", err)
	if !show.Stat || !strings.Contains(show.Content, "README.md") {
		t.Fatalf("show = %#v", show)
	}
}

func TestGitManagerStatusIgnored(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	initGitRepo(t, dir)
	testutil.FailErr(t, "write gitignore", os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("ignored.txt\n"), 0o644))
	testutil.FailErr(t, "write ignored", os.WriteFile(filepath.Join(dir, "ignored.txt"), []byte("secret\n"), 0o644))
	testutil.FailErr(t, "write tracked", os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("public\n"), 0o644))

	mgr := NewManager()
	entries, err := mgr.StatusIgnored(ctx, dir, []string{"ignored.txt", "tracked.txt"})
	testutil.FailErr(t, "StatusIgnored", err)
	if len(entries) != 1 || entries[0].Path != "ignored.txt" || entries[0].Status != "!!" {
		t.Fatalf("expected 1 ignored entry, got %#v", entries)
	}
}
