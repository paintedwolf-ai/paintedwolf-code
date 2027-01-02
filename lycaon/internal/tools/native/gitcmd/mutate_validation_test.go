package gitcmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/confine"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

type failingPruneBackend struct {
	Backend
	err error
}

func (b failingPruneBackend) PruneWorktrees(context.Context, string) error {
	return b.err
}

func failingLaunch(_ context.Context, _ tools.ToolContext, _, _ string, _ []confine.HostService) (lycexec.LaunchPlan, func(context.Context, tools.AgentLaunchOutcome), error) {
	return lycexec.LaunchPlan{}, nil, errors.New("launch binding unavailable")
}

func TestMutateOperandAndPreconditionRefusalsPreserveNoEffect(t *testing.T) {
	h := newHarness(t)
	h.git("reset", "--hard", "HEAD")
	h.git("clean", "-fd")

	cases := []struct {
		name string
		argv []string
		code string
	}{
		{"commit no-edit without amend or sequence", []string{"git", "commit", "--no-edit"}, "COMMAND_OPERAND_INVALID"},
		{"restore outside workspace", []string{"git", "restore", "../escape.txt"}, "SURVEY_PATH_ESCAPE"},
		{"checkout multiple refs before dash", []string{"git", "checkout", "HEAD", "main", "--", "a.txt"}, "COMMAND_OPERAND_INVALID"},
		{"checkout path outside workspace", []string{"git", "checkout", "--", "../escape.txt"}, "SURVEY_PATH_ESCAPE"},
		{"checkout multiple operands without dash", []string{"git", "checkout", "a.txt", "b.txt"}, "COMMAND_OPERAND_INVALID"},
		{"stash push outside workspace", []string{"git", "stash", "push", "--", "../escape.txt"}, "SURVEY_PATH_ESCAPE"},
		{"reset multiple refs before dash", []string{"git", "reset", "HEAD", "main", "--", "a.txt"}, "COMMAND_OPERAND_INVALID"},
		{"reset hard multiple refs", []string{"git", "reset", "--hard", "HEAD", "main"}, "COMMAND_OPERAND_INVALID"},
		{"reset hard with path", []string{"git", "reset", "--hard", "--", "a.txt"}, "COMMAND_OPERAND_INVALID"},
		{"reset path outside workspace", []string{"git", "reset", "--", "../escape.txt"}, "SURVEY_PATH_ESCAPE"},
		{"clean outside workspace", []string{"git", "clean", "-f", "../escape.txt"}, "SURVEY_PATH_ESCAPE"},
		{"worktree remove outside workspace", []string{"git", "worktree", "remove", "../escape-wt"}, "SURVEY_PATH_ESCAPE"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := h.exec(tc.argv...)
			r.refused(t, tc.name, tc.code)
			if r.result.EffectCertainty != toolcontract.EffectNone {
				t.Fatalf("%s: EffectCertainty = %q, want %q", tc.name, r.result.EffectCertainty, toolcontract.EffectNone)
			}
		})
	}
}

func TestCleanTreeNoOpStashAndUnbornAmendReportNoEffect(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.git("reset", "--hard", "HEAD")
	h.git("clean", "-fd")

	head, stashes := h.git("rev-parse", "HEAD"), h.git("stash", "list")
	stash := h.exec("git", "stash", "push")
	if stash.err != nil || stash.result.Status != 0 || stash.result.EffectCertainty != toolcontract.EffectNone {
		t.Fatalf("clean stash push: result=%+v err=%v stderr=%q", stash.result, stash.err, stash.stderr)
	}
	if got := h.git("stash", "list"); got != stashes {
		t.Fatalf("clean stash push changed the stash list from %q to %q", stashes, got)
	}
	if got := h.git("rev-parse", "HEAD"); got != head {
		t.Fatalf("clean stash push moved HEAD from %q to %q", head, got)
	}
	if got := h.git("status", "--porcelain"); got != "" {
		t.Fatalf("clean stash push left tracked changes: %q", got)
	}

	restore := h.exec("git", "restore", ".")
	if restore.err != nil || restore.result.Status != 0 || restore.result.EffectCertainty != toolcontract.EffectNone {
		t.Fatalf("clean restore: result=%+v err=%v stderr=%q", restore.result, restore.err, restore.stderr)
	}

	unborn := newUninitializedHarness(t)
	if out, stderr, status := unborn.direct(unborn.root, "init", "-q", "-b", "main"); status != 0 {
		t.Fatalf("init unborn repo: %d %s %s", status, out, stderr)
	}
	amend := unborn.exec("git", "commit", "--amend", "--no-edit")
	if amend.err == nil && amend.result.Status == 0 {
		t.Fatalf("expected unborn amend --no-edit to fail, got %+v", amend.result)
	}
	if amend.result.EffectCertainty != toolcontract.EffectNone {
		t.Fatalf("unborn amend EffectCertainty = %q, want %q", amend.result.EffectCertainty, toolcontract.EffectNone)
	}
}

// Git restores what it tracks in a folder, whatever else lies there.
func TestRestoreOfAFolderTakesItsTrackedFiles(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		options []string
		// work and staged are the texts that the file and the index then have.
		work, staged string
	}{
		"from the index":            {nil, "staged\n", "staged\n"},
		"the index":                 {[]string{"--staged"}, "edited here\n", "second\n"},
		"both":                      {[]string{"--staged", "--worktree"}, "second\n", "second\n"},
		"from a commit":             {[]string{"--source", "HEAD~1"}, "first\n", "staged\n"},
		"the index from a commit":   {[]string{"--source", "HEAD~1", "--staged"}, "edited here\n", "first\n"},
		"both from an older commit": {[]string{"--source", "HEAD~1", "--staged", "--worktree"}, "first\n", "first\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			h.git("reset", "--hard", "HEAD")
			h.git("clean", "-fd")
			file := "sub/grün.txt"
			h.write(file, "first\n")
			h.git("add", "-A")
			h.git("commit", "-q", "-m", "first")
			h.write(file, "second\n")
			h.git("commit", "-q", "-a", "-m", "second")
			h.write(file, "staged\n")
			h.git("add", "-A")
			h.write(file, "edited here\n")
			h.write("sub/untracked.txt", "mine\n")
			got := h.exec(append(append([]string{"git", "restore"}, tc.options...), "sub")...)
			if got.err != nil || got.result.Status != 0 {
				t.Fatalf("restore: %+v %v %q", got.result, got.err, got.stderr)
			}
			if work, staged := h.read(file), h.git("show", ":"+file); work != tc.work || staged != tc.staged || h.read("sub/untracked.txt") != "mine\n" {
				t.Fatalf("the file holds %q and the index %q, want %q and %q", work, staged, tc.work, tc.staged)
			}
		})
	}
	h := newHarness(t)
	if got := h.exec("git", "restore", "--source", "absent", "."); got.result.Status != 128 || got.result.EffectCertainty != toolcontract.EffectNone {
		t.Fatalf("restore from no commit: %+v %v %q", got.result, got.err, got.stderr)
	}
}

func TestWorktreeAndInitFailurePathsReportNoEffect(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.git("reset", "--hard", "HEAD")
	h.git("clean", "-fd")

	// Add worktree to an invalid ref fails with EffectNone.
	addFail := h.exec("git", "worktree", "add", "wt-bad-ref", "nonexistent-ref-xyz")
	if addFail.err == nil && addFail.result.Status == 0 {
		t.Fatalf("expected worktree add with bad ref to fail")
	}
	if addFail.result.EffectCertainty != toolcontract.EffectNone {
		t.Fatalf("worktree add bad ref EffectCertainty = %q, want %q", addFail.result.EffectCertainty, toolcontract.EffectNone)
	}

	// Remove nonexistent worktree inside workspace fails with EffectNone.
	rmFail := h.exec("git", "worktree", "remove", "does-not-exist-wt")
	if rmFail.err == nil && rmFail.result.Status == 0 {
		t.Fatalf("expected worktree remove of missing dir to fail")
	}
	if rmFail.result.EffectCertainty != toolcontract.EffectNone {
		t.Fatalf("worktree remove missing EffectCertainty = %q, want %q", rmFail.result.EffectCertainty, toolcontract.EffectNone)
	}

	// Prune worktrees error surfaces with EffectNone.
	hPrune := newHarness(t)
	hPrune.owners.Git = failingPruneBackend{Backend: hPrune.owners.Git, err: errors.New("prune failed")}
	pruneFail := hPrune.exec("git", "worktree", "prune")
	if pruneFail.err == nil && pruneFail.result.Status == 0 {
		t.Fatalf("expected worktree prune error")
	}
	if pruneFail.result.EffectCertainty != toolcontract.EffectNone {
		t.Fatalf("worktree prune error EffectCertainty = %q, want %q", pruneFail.result.EffectCertainty, toolcontract.EffectNone)
	}

	// Launch binding failure on worktree add/remove/prune and git init reports EffectNone.
	hLaunch := newHarness(t)
	hLaunch.owners.Launch = failingLaunch
	for _, argv := range [][]string{
		{"git", "worktree", "add", "wt-launch", "HEAD"},
		{"git", "worktree", "remove", "wt-launch"},
		{"git", "worktree", "prune"},
		{"git", "init", "subrepo"},
	} {
		r := hLaunch.exec(argv...)
		if r.err == nil {
			t.Fatalf("%v: expected launch bind error, got result=%+v", argv, r.result)
		}
		if r.result.EffectCertainty != toolcontract.EffectNone {
			t.Fatalf("%v: EffectCertainty = %q, want %q", argv, r.result.EffectCertainty, toolcontract.EffectNone)
		}
	}
}

func TestCloneAndPullValidationAndFailurePathsReportNoEffect(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.git("reset", "--hard", "HEAD")
	h.git("clean", "-fd")

	origin := h.bareRemote(t, "origin.git")
	h.approveWrite(origin)
	h.git("remote", "add", "origin", origin)
	if push := h.exec("git", "push", "origin", "main"); push.err != nil || push.result.Status != 0 {
		t.Fatalf("seed origin: %+v %v %s", push.result, push.err, push.stderr)
	}

	// Clone with invalid branch name refused before running git.
	badBranch := h.exec("git", "clone", "-b", " -bad", origin, "clone-bad-branch")
	badBranch.refused(t, "invalid clone branch", "COMMAND_OPERAND_INVALID")
	if badBranch.result.EffectCertainty != toolcontract.EffectNone {
		t.Fatalf("invalid clone branch EffectCertainty = %q, want %q", badBranch.result.EffectCertainty, toolcontract.EffectNone)
	}

	// Clone to unapproved outside destination refused.
	outsideDest := filepath.Join(t.TempDir(), "outside-clone")
	esc := h.exec("git", "clone", origin, outsideDest)
	esc.refused(t, "clone destination escape", "SURVEY_PATH_ESCAPE")
	if esc.result.EffectCertainty != toolcontract.EffectNone {
		t.Fatalf("clone escape EffectCertainty = %q, want %q", esc.result.EffectCertainty, toolcontract.EffectNone)
	}

	// Clone into an existing non-empty directory returns status 128 and EffectNone.
	existing := filepath.Join(h.root, "existing-dest")
	testutil.FailErr(t, "mkdir existing-dest", os.MkdirAll(existing, 0o755))
	testutil.FailErr(t, "write existing file", os.WriteFile(filepath.Join(existing, "f.txt"), []byte("x\n"), 0o644))
	existsRes := h.exec("git", "clone", origin, "existing-dest")
	if existsRes.err != nil || existsRes.result.Status != 128 || existsRes.result.EffectCertainty != toolcontract.EffectNone {
		t.Fatalf("clone existing dest: result=%+v err=%v stderr=%q", existsRes.result, existsRes.err, existsRes.stderr)
	}

	// Clone with a nonexistent branch fails with non-zero exit and EffectNone.
	missingBranch := h.exec("git", "clone", "-b", "no-such-branch", origin, "clone-missing-branch")
	if missingBranch.err != nil || missingBranch.result.Status == 0 || missingBranch.result.EffectCertainty != toolcontract.EffectNone {
		t.Fatalf("clone missing branch: result=%+v err=%v stderr=%q", missingBranch.result, missingBranch.err, missingBranch.stderr)
	}

	if _, err := os.Lstat(filepath.Join(h.root, "clone-missing-branch")); !os.IsNotExist(err) {
		t.Fatalf("failed clone claimed no effect but left its destination: %v", err)
	}

	// Pull and clone fail with EffectNone when launch binding fails.
	h.owners.Launch = failingLaunch
	for _, argv := range [][]string{
		{"git", "pull", "origin", "main"},
		{"git", "clone", origin, "clone-launch-fail"},
	} {
		r := h.exec(argv...)
		if r.err == nil {
			t.Fatalf("%v: expected launch bind error, got result=%+v", argv, r.result)
		}
		if r.result.EffectCertainty != toolcontract.EffectNone {
			t.Fatalf("%v: EffectCertainty = %q, want %q", argv, r.result.EffectCertainty, toolcontract.EffectNone)
		}
	}
}

func TestOwnerPreconditionsAndMissingFilesystemReportNoEffect(t *testing.T) {
	t.Parallel()
	h := newHarness(t)

	// Unprepared command fails cleanly with EffectNone.
	var stdout, stderr bytes.Buffer
	res, err := (Prepared{}).InvokeOwner(t.Context(), h.tc, commandprogram.Streams{Output: &stdout, Error: &stderr})
	if err == nil || res.EffectCertainty != toolcontract.EffectNone {
		t.Fatalf("unprepared InvokeOwner: res=%+v err=%v", res, err)
	}

	// Missing Launch authority returns ErrLaunchAuthorityRequired with EffectNone.
	hNoLaunch := newHarness(t)
	hNoLaunch.owners.Launch = nil
	noLaunchRes := hNoLaunch.exec("git", "status")
	if !errors.Is(noLaunchRes.err, gitexec.ErrLaunchAuthorityRequired) || noLaunchRes.result.EffectCertainty != toolcontract.EffectNone {
		t.Fatalf("nil Launch: res=%+v err=%v", noLaunchRes.result, noLaunchRes.err)
	}

	// File mutation without a filesystem owner fails with EffectNone.
	hNoFS := newHarness(t)
	hNoFS.filesystem = nil
	noFSRes := hNoFS.exec("git", "rm", "a.txt")
	if noFSRes.err == nil || noFSRes.result.EffectCertainty != toolcontract.EffectNone {
		t.Fatalf("nil filesystem git rm: res=%+v err=%v", noFSRes.result, noFSRes.err)
	}
}
