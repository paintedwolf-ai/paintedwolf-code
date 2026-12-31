package gitcmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestGitGrepReadWorktreeBoundary(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	outside := t.TempDir()

	testutil.FailErr(t, "write regular", os.WriteFile(filepath.Join(root, "good.txt"), []byte("hello"), 0o600))
	testutil.FailErr(t, "write large", os.WriteFile(filepath.Join(root, "large.txt"), []byte(strings.Repeat("x", 64)), 0o600))
	testutil.FailErr(t, "write in-root link", os.Symlink("good.txt", filepath.Join(root, "inroot-link")))

	outsideFile := filepath.Join(outside, "secret.txt")
	testutil.FailErr(t, "write outside file", os.WriteFile(outsideFile, []byte("secret"), 0o600))
	testutil.FailErr(t, "write outside link", os.Symlink("secret.txt", filepath.Join(outside, "ext-link")))
	testutil.FailErr(t, "symlink escape dir", os.Symlink(outside, filepath.Join(root, "escape")))

	g := &gitGrep{ctx: t.Context(), root: root, limit: 32}

	// Positive 1: reads regular file inside root.
	data, ok, err := g.readWorktree("good.txt")
	testutil.FailErr(t, "readWorktree regular", err)
	if !ok || string(data) != "hello" {
		t.Fatalf("readWorktree(good.txt) = (%q, %v), want (hello, true)", data, ok)
	}

	// Positive 2: returns literal link target for in-root symlink.
	linkData, ok, err := g.readWorktree("inroot-link")
	testutil.FailErr(t, "readWorktree inroot-link", err)
	if !ok || string(linkData) != "good.txt" {
		t.Fatalf("readWorktree(inroot-link) = (%q, %v), want (good.txt, true)", linkData, ok)
	}

	// Negative 1: parent traversal is refused.
	if _, ok, err := g.readWorktree("../" + filepath.Base(outside) + "/secret.txt"); err == nil && ok {
		t.Fatal("readWorktree admitted parent traversal")
	}

	// Negative 2: symlinked parent directory escaping root is refused for both regular and symlink leaves.
	if _, ok, err := g.readWorktree("escape/secret.txt"); err == nil && ok {
		t.Fatal("readWorktree read regular file through symlinked parent dir")
	}
	if _, ok, err := g.readWorktree("escape/ext-link"); err == nil && ok {
		t.Fatal("readWorktree read symlink target through symlinked parent dir")
	}

	// Negative 3: oversized file is rejected with COMMAND_LIMIT_EXCEEDED.
	_, _, err = g.readWorktree("large.txt")
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != policycode.CommandLimitExceeded {
		t.Fatalf("readWorktree(large.txt) err = %v, want COMMAND_LIMIT_EXCEEDED", err)
	}
}

func TestGitCommitAndMutatePathsBoundary(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "external.txt")
	testutil.FailErr(t, "write outside", os.WriteFile(outsideFile, []byte("outside"), 0o600))

	// Positive: in-repo subdir path stages and commits cleanly.
	h.write("sub/ok.txt", "ok\n")
	if r := h.exec("git", "add", "sub"); r.err != nil || r.result.Status != 0 {
		t.Fatalf("git add sub failed: status=%d err=%v stderr=%q", r.result.Status, r.err, r.stderr)
	}
	if r := h.exec("git", "commit", "-m", "add sub", "sub"); r.err != nil || r.result.Status != 0 {
		t.Fatalf("git commit sub failed: status=%d err=%v stderr=%q", r.result.Status, r.err, r.stderr)
	}

	// Negative: a path outside the project, and one inside it but outside the
	// repository, are refused before staging or committing.
	h.write("nested/ok.txt", "ok\n")
	nested := filepath.Join(h.root, "nested")
	if _, stderr, status := h.direct(nested, "init", "-q", "-b", "main"); status != 0 {
		t.Fatalf("init nested repository: %s", stderr)
	}
	if r := h.exec("git", "-C", "nested", "add", "ok.txt"); r.err != nil || r.result.Status != 0 {
		t.Fatalf("git add in nested repository failed: %+v %v %q", r.result, r.err, r.stderr)
	}
	for _, tc := range []struct{ dir, path, code string }{
		{".", "../" + filepath.Base(outside) + "/external.txt", "SURVEY_PATH_ESCAPE"},
		{"nested", "../new.txt", "GIT_PATH_DENIED"},
	} {
		state := func() [2]string {
			head, _, _ := h.direct(filepath.Join(h.root, tc.dir), "rev-parse", "--verify", "HEAD")
			index, _, _ := h.direct(filepath.Join(h.root, tc.dir), "ls-files", "--stage")
			return [2]string{head, index}
		}
		before := state()
		for _, words := range [][]string{{"add", tc.path}, {"commit", "-m", "escape", tc.path}} {
			r := h.exec(append([]string{"git", "-C", tc.dir}, words...)...)
			r.refused(t, "git "+words[0]+" "+tc.path, tc.code)
			if r.result.EffectCertainty != toolcontract.EffectNone {
				t.Fatalf("git %s %s = %+v, want no effect", words[0], tc.path, r.result)
			}
		}
		if after := state(); after != before {
			t.Fatalf("refused paths changed %s from %q to %q", tc.dir, before, after)
		}
	}
}

func TestActiveSequenceAndWriteRootBoundary(t *testing.T) {
	t.Parallel()
	gitDir := t.TempDir()

	// Clean gitDir reports no active sequence.
	if got := activeSequence(gitDir); got != "" {
		t.Fatalf("activeSequence(clean) = %q, want empty", got)
	}
	if got := activeSequence(filepath.Join(gitDir, "nonexistent")); got != "" {
		t.Fatalf("activeSequence(nonexistent) = %q, want empty", got)
	}

	// Fixed metadata markers under gitDir are detected accurately.
	testutil.FailErr(t, "write REVERT_HEAD", os.WriteFile(filepath.Join(gitDir, "REVERT_HEAD"), []byte("deadbeef\n"), 0o600))
	if got := activeSequence(gitDir); got != "revert" {
		t.Fatalf("activeSequence(REVERT_HEAD) = %q, want revert", got)
	}
	testutil.FailErr(t, "write CHERRY_PICK_HEAD", os.WriteFile(filepath.Join(gitDir, "CHERRY_PICK_HEAD"), []byte("deadbeef\n"), 0o600))
	if got := activeSequence(gitDir); got != "cherry-pick" {
		t.Fatalf("activeSequence(CHERRY_PICK_HEAD) = %q, want cherry-pick", got)
	}
	testutil.FailErr(t, "mkdir rebase-merge", os.MkdirAll(filepath.Join(gitDir, "rebase-merge"), 0o755))
	if got := activeSequence(gitDir); got != "rebase" {
		t.Fatalf("activeSequence(rebase-merge) = %q, want rebase", got)
	}

	// writeRoot: existing file/dangling-symlink returns path itself (via Lstat); missing returns parent dir.
	dir := t.TempDir()
	existing := filepath.Join(dir, "exists.txt")
	testutil.FailErr(t, "write existing", os.WriteFile(existing, []byte("x"), 0o600))
	dangling := filepath.Join(dir, "dangling")
	testutil.FailErr(t, "write dangling symlink", os.Symlink(filepath.Join(dir, "nowhere"), dangling))
	missing := filepath.Join(dir, "missing.txt")

	if got := writeRoot(existing); got != existing {
		t.Fatalf("writeRoot(existing) = %q, want %q", got, existing)
	}
	if got := writeRoot(dangling); got != dangling {
		t.Fatalf("writeRoot(dangling) = %q, want %q (Lstat must not follow)", got, dangling)
	}
	if got := writeRoot(missing); got != dir {
		t.Fatalf("writeRoot(missing) = %q, want %q", got, dir)
	}
}
