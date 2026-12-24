package git

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	lyexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/gitlease"
	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestMachineOutputPreservesUnusualPathsAndMixedStatus(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	initGitRepo(t, dir)
	ctx := context.Background()
	path := " leading\nname\t.txt"
	absPath := filepath.Join(dir, path)
	testutil.FailErr(t, "write initial path", os.WriteFile(absPath, []byte("one\n"), 0o600))
	runTestGit(t, dir, "add", "--", path)
	runTestGit(t, dir, "commit", "-m", "initial")

	testutil.FailErr(t, "write staged path", os.WriteFile(absPath, []byte("two\n"), 0o600))
	runTestGit(t, dir, "add", "--", path)
	testutil.FailErr(t, "write unstaged path", os.WriteFile(absPath, []byte("three\n"), 0o600))

	mgr := NewManager()
	status, err := mgr.Status(ctx, dir)
	testutil.FailErr(t, "read status", err)
	if status.StagedCount != 1 || status.UnstagedCount != 1 {
		t.Fatalf("counts = staged %d unstaged %d, want 1/1", status.StagedCount, status.UnstagedCount)
	}
	if len(status.Files) != 1 || status.Files[0].Path != path || status.Files[0].Status != "MM" {
		t.Fatalf("status files = %#v", status.Files)
	}

	stats, err := mgr.DiffStat(ctx, dir, GitDiffOpts{Paths: []string{path}})
	testutil.FailErr(t, "read diff stat", err)
	if len(stats) != 1 || stats[0].Path != path {
		t.Fatalf("diff stats = %#v", stats)
	}
	touches, err := mgr.LastTouchByPath(ctx, dir)
	testutil.FailErr(t, "read last touch", err)
	if _, ok := touches[path]; !ok {
		t.Fatalf("last touch omitted unusual path: %#v", touches)
	}
}

// One file name that is not UTF-8 is counted. Every other change keeps its path.
func TestChangesStayVisibleBesideANameThatIsNotUTF8(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	initGitRepo(t, dir)
	testutil.FailErr(t, "write tracked file", os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("one\n"), 0o600))
	runTestGit(t, dir, "add", "tracked.txt")
	runTestGit(t, dir, "commit", "-m", "initial")
	blob := strings.TrimSpace(runTestGit(t, dir, "rev-parse", "HEAD:tracked.txt"))
	// Not every file system stores such a name, so only the index holds it.
	runTestGit(t, dir, "update-index", "--add", "--cacheinfo", "100644,"+blob+",caf\xe9.txt")
	testutil.FailErr(t, "edit tracked file", os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("two\n"), 0o600))
	testutil.FailErr(t, "write new file", os.WriteFile(filepath.Join(dir, "new.txt"), []byte("new\n"), 0o600))

	mgr := NewManager()
	want := []string{"new.txt", "tracked.txt"}
	status, err := mgr.Status(t.Context(), dir)
	testutil.FailErr(t, "read status", err)
	var shown []string
	for _, file := range status.Files {
		shown = append(shown, file.Path)
	}
	slices.Sort(shown)
	if !slices.Equal(shown, want) || !slices.Equal(status.Unnamed, []string{"AD"}) || status.ChangedCount() != 3 || status.StagedCount != 1 || status.UnstagedCount != 3 {
		t.Errorf("status = %+v", status)
	}
	changed, unnamed, err := mgr.ChangedPaths(t.Context(), dir)
	testutil.FailErr(t, "read changed paths", err)
	slices.Sort(changed)
	if !slices.Equal(changed, want) || unnamed != 1 {
		t.Errorf("changed paths = %v and %d unnamed", changed, unnamed)
	}
	commit, err := mgr.CommitStatus(t.Context(), dir)
	testutil.FailErr(t, "read commit status", err)
	if len(commit.Files) != 2 || commit.Unnamed != 1 {
		t.Errorf("commit status = %+v", commit)
	}
	state, err := readRepositoryState(t.Context(), dir)
	testutil.FailErr(t, "read repository state", err)
	if !state.Dirty {
		t.Error("repository state is clean")
	}

	// A person can discard it all: the discard addresses no file by name.
	discarded, err := mgr.Operate(t.Context(), dir, OperationRequest{Kind: "reset", Mode: "hard", IncludeUntracked: true})
	testutil.FailErr(t, "discard changes", err)
	if left := runTestGit(t, dir, "status", "--porcelain"); discarded.Status != OperationCompleted || left != "" {
		t.Errorf("discard = %+v, left %q", discarded, left)
	}
}

// A rename needs both names, so one that is not UTF-8 leaves the change counted.
func TestRenameWithANameThatIsNotUTF8IsOneCountedChange(t *testing.T) {
	t.Parallel()
	for _, names := range [][2]string{{"caf\xe9.txt", "old.txt"}, {"new.txt", "caf\xe9.txt"}} {
		read, err := gitstate.ParseStatus([]byte(strings.Join([]string{"R  " + names[0], names[1], " M kept.txt", ""}, "\x00")))
		testutil.FailErr(t, "parse status", err)
		if len(read.Changes) != 1 || read.Changes[0].Path != "kept.txt" ||
			!slices.Equal(read.Unnamed, []gitstate.Change{{Code: "R ", Path: names[0], From: names[1]}}) {
			t.Errorf("status of %q = %+v", names, read)
		}
		long, err := parseCommitStatus([]byte(strings.Join([]string{"# branch.oid abc",
			"2 R. N... 100644 100644 100644 a a R100 " + names[0], names[1], "? kept.txt", ""}, "\x00")))
		testutil.FailErr(t, "parse commit status", err)
		if len(long.Files) != 1 || long.Files[0].Path != "kept.txt" || long.Unnamed != 1 {
			t.Errorf("commit status of %q = %+v", names, long)
		}
	}
}

func TestRepositoryMutationLeaseSpansLinkedWorktrees(t *testing.T) {
	t.Parallel()
	mgr, dir := initWorktreeRepo(t)
	base, err := mgr.Branch(t.Context(), dir)
	testutil.FailErr(t, "read base branch", err)
	linked := filepath.Join(worktreeParent(t), "lease-linked")
	testutil.FailErr(t, "add linked worktree", mgr.AddWorktree(t.Context(), dir, linked, "session/lease", base))

	release, err := gitlease.Repository(t.Context(), dir)
	testutil.FailErr(t, "acquire primary lease", err)
	defer release()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	secondRelease, err := gitlease.Repository(ctx, linked)
	if secondRelease != nil {
		secondRelease()
	}
	if err == nil {
		t.Fatal("linked worktree acquired a repository lease while primary held it")
	}
}

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = lyexec.InheritedEnviron()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return string(out)
}
