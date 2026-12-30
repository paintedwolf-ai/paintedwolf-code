package git

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func runGitCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestBisectMainAndLinkedWorktreeAreIndependent(t *testing.T) {
	ctx := t.Context()
	mainDir := t.TempDir()
	runGitCmd(t, mainDir, "init", "-b", "main")

	var oids []string
	for _, name := range []string{"c1", "c2", "c3"} {
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(mainDir, "file.txt"), []byte(name+"\n"), 0o644))
		runGitCmd(t, mainDir, "add", "file.txt")
		runGitCmd(t, mainDir, "commit", "-m", name)
		oids = append(oids, runGitCmd(t, mainDir, "rev-parse", "HEAD"))
	}

	wtDir := filepath.Join(t.TempDir(), "linked-wt")
	runGitCmd(t, mainDir, "worktree", "add", "-b", "wt-branch", wtDir, "HEAD")

	// Start independent bisects in main (bad=c3, good=c1) and linked worktree (bad=c2, good=c1).
	testutil.FailErr(t, "WriteBisect main", WriteBisect(ctx, mainDir, map[string]string{
		"BISECT_START": "main\n",
		"BISECT_TERMS": "bad\ngood\n",
	}, "# main bisect\n", map[string]string{
		"refs/bisect/bad":             oids[2],
		"refs/bisect/good-" + oids[0]: oids[0],
	}))
	testutil.FailErr(t, "WriteBisect linked", WriteBisect(ctx, wtDir, map[string]string{
		"BISECT_START": "wt-branch\n",
		"BISECT_TERMS": "bad\ngood\n",
	}, "# linked bisect\n", map[string]string{
		"refs/bisect/bad":             oids[1],
		"refs/bisect/good-" + oids[0]: oids[0],
	}))

	// Compare ReadBisect with what Git itself reports for each worktree.
	mainState, err := ReadBisect(ctx, mainDir)
	testutil.FailErr(t, "ReadBisect main", err)
	wtState, err := ReadBisect(ctx, wtDir)
	testutil.FailErr(t, "ReadBisect linked", err)

	gitMainRefs := runGitCmd(t, mainDir, "for-each-ref", "--format=%(refname) %(objectname)", "refs/bisect/")
	gitWTRefs := runGitCmd(t, wtDir, "for-each-ref", "--format=%(refname) %(objectname)", "refs/bisect/")

	if !strings.Contains(gitMainRefs, "refs/bisect/bad "+oids[2]) {
		t.Fatalf("git main refs = %q, want bad=%s", gitMainRefs, oids[2])
	}
	if !strings.Contains(gitWTRefs, "refs/bisect/bad "+oids[1]) {
		t.Fatalf("git linked refs = %q, want bad=%s", gitWTRefs, oids[1])
	}
	if mainState.Bad != oids[2] || len(mainState.Good) != 1 || mainState.Good[0] != oids[0] {
		t.Fatalf("main ReadBisect = %+v, want bad=%s good=[%s]", mainState, oids[2], oids[0])
	}
	if wtState.Bad != oids[1] || len(wtState.Good) != 1 || wtState.Good[0] != oids[0] {
		t.Fatalf("linked ReadBisect = %+v, want bad=%s good=[%s]", wtState, oids[1], oids[0])
	}

	// Clearing the linked worktree's bisect must leave main's bisect untouched.
	_, err = ClearBisect(ctx, wtDir)
	testutil.FailErr(t, "ClearBisect linked", err)
	if got := runGitCmd(t, wtDir, "for-each-ref", "refs/bisect/"); got != "" {
		t.Fatalf("linked worktree still has bisect refs after ClearBisect: %q", got)
	}
	mainAfter, err := ReadBisect(ctx, mainDir)
	testutil.FailErr(t, "ReadBisect main after linked clear", err)
	if !mainAfter.Active || mainAfter.Bad != oids[2] {
		t.Fatalf("main bisect lost after linked clear: %+v", mainAfter)
	}
}
