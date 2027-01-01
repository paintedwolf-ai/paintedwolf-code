package gitcmd

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestRestoreFolderFromSourceKeepsExactNames(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.git("reset", "-q", "--hard")
	names := []string{" sub first.txt", "sub/line\nbreak.txt ", "sub/\"ü\".txt", "sub/plain.txt", "sub/[a].txt"}
	for _, name := range names {
		h.write(name, "old\n")
	}
	h.git("add", "-A")
	h.git("commit", "-q", "-m", "old")
	h.git("tag", "old")
	h.git("mv", "sub/plain.txt", "sub/renamed.txt")
	for _, name := range names {
		if name != "sub/plain.txt" {
			h.write(name, "new\n")
		}
	}
	h.git("add", "-A")
	h.git("commit", "-q", "-m", "new")

	if r := h.exec("git", "restore", "-s", "old", "sub"); r.err != nil || r.result.Status != 0 {
		t.Fatalf("restore: %+v err=%v stderr=%q", r.result, r.err, r.stderr)
	}
	for _, name := range names[1:] {
		if got := h.read(name); got != "old\n" {
			t.Errorf("%q = %q after the restore", name, got)
		}
	}
	if got := h.read(names[0]); got != "new\n" {
		t.Errorf("the restore reached %q outside its folder: %q", names[0], got)
	}
	if !h.absent("sub/renamed.txt") {
		t.Error("a file absent from the source stayed")
	}
	if r := h.exec("git", "restore", "-s", "old", "."); r.err != nil || r.result.Status != 0 {
		t.Fatalf("restore everything: %+v err=%v stderr=%q", r.result, r.err, r.stderr)
	}
	if got := h.read(names[0]); got != "old\n" {
		t.Errorf("%q = %q after the restore", names[0], got)
	}
}

// reviewed collects the repository paths of each review.
func (h *harness) reviewed() *[]string {
	paths := &[]string{}
	h.tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
		for _, change := range changes {
			rel, err := filepath.Rel(h.root, change.Path)
			if err != nil {
				return err
			}
			*paths = append(*paths, string(change.Preview.Target)+":"+filepath.ToSlash(rel))
		}
		return nil
	}
	return paths
}

func TestRestoreFolderFromSourceLeavesFilesGitDoesNotTrack(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.git("reset", "-q", "--hard")
	h.git("tag", "old")
	h.write("sub/b.txt", "changed\n")
	h.write("sub/later.txt", "later\n")
	h.git("add", "-A")
	h.git("commit", "-q", "-m", "later")
	h.git("rm", "-q", "sub/later.txt")
	h.write("sub/new.txt", "untracked\n")
	reviewed := h.reviewed()

	r := h.exec("git", "restore", "-s", "old", "sub")
	if r.err != nil || r.result.Status != 0 || r.result.EffectCertainty != toolcontract.EffectCompleted {
		t.Fatalf("restore: %+v err=%v stderr=%q", r.result, r.err, r.stderr)
	}
	if got := h.read("sub/b.txt"); got != "bee\n" {
		t.Errorf("sub/b.txt = %q", got)
	}
	if got := h.read("sub/new.txt"); got != "untracked\n" {
		t.Errorf("untracked file = %q", got)
	}
	if want := []string{":sub/b.txt"}; !slices.Equal(*reviewed, want) {
		t.Errorf("reviewed %q, want %q", *reviewed, want)
	}
}

func TestRestoreFolderReviewsOnlyTheSideItRestores(t *testing.T) {
	t.Parallel()
	index := string(tools.FileChangeTargetIndex) + ":"
	for _, tc := range []struct {
		name  string
		flags []string
		want  []string
	}{
		{"work tree from index", nil, []string{":sub/b.txt", ":sub/index.txt"}},
		{"work tree from source", []string{"-s", "HEAD"}, []string{":sub/b.txt"}},
		{"index", []string{"--staged"}, []string{index + "sub/index.txt"}},
		{"both", []string{"-s", "HEAD", "--staged", "--worktree"}, []string{":sub/b.txt", index + "sub/index.txt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			h.git("reset", "-q", "--hard")
			h.write("sub/index.txt", "committed\n")
			h.git("add", "-A")
			h.git("commit", "-q", "-m", "index file")
			h.write("sub/index.txt", "staged\n")
			h.exec("git", "add", "sub/index.txt")
			h.write("sub/index.txt", "committed\n")
			h.write("sub/b.txt", "edited\n")
			reviewed := h.reviewed()
			r := h.exec(append(append([]string{"git", "restore"}, tc.flags...), "sub")...)
			if r.err != nil || r.result.Status != 0 {
				t.Fatalf("restore: %+v err=%v stderr=%q", r.result, r.err, r.stderr)
			}
			if !slices.Equal(*reviewed, tc.want) {
				t.Errorf("reviewed %q, want %q", *reviewed, tc.want)
			}
			recorded := sessionStaged(h.owners, h.tc.ChatSessionID(), h.root)
			if unstaged := slices.Contains(tc.flags, "--staged"); slices.Contains(recorded, "sub/index.txt") == unstaged {
				t.Errorf("recorded as staged: %q", recorded)
			}
		})
	}
}

func TestRestoreBringsBackADeletedFolder(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.git("reset", "-q", "--hard")
	h.write("sub/c.txt", "sea\n")
	h.git("add", "-A")
	h.git("commit", "-q", "-m", "two files")
	h.git("tag", "old")
	h.git("rm", "-q", "-r", "sub")
	h.git("commit", "-q", "-m", "without the folder")
	h.write("sub", "a file with the folder's name\n")
	h.git("add", "-A")
	h.git("commit", "-q", "-m", "file instead")
	reviewed := h.reviewed()
	r := h.exec("git", "restore", "-s", "old", "sub")
	if r.err != nil || r.result.Status != 0 {
		t.Fatalf("restore: %+v err=%v stderr=%q", r.result, r.err, r.stderr)
	}
	if want := []string{":sub", ":sub/b.txt", ":sub/c.txt"}; !slices.Equal(*reviewed, want) {
		t.Errorf("reviewed %q, want %q", *reviewed, want)
	}
	if h.read("sub/b.txt") != "bee\n" || h.read("sub/c.txt") != "sea\n" {
		t.Error("the folder's files did not come back")
	}
}

// Git itself deletes or empties a file recorded with git add -N.
func TestRestoreShowsWhatHappensToAnIntendedFile(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.git("reset", "-q", "--hard")
	h.write("sub/intended.txt", "typed\n")
	h.git("add", "-N", "sub/intended.txt")
	h.write("sub/b.txt", "edited\n")
	reviewed := h.reviewed()
	if r := h.exec("git", "restore", "sub"); r.err != nil || r.result.Status != 0 {
		t.Fatalf("restore: %+v err=%v stderr=%q", r.result, r.err, r.stderr)
	}
	if want := []string{":sub/b.txt"}; !slices.Equal(*reviewed, want) || h.read("sub/intended.txt") != "typed\n" {
		t.Fatalf("reviewed %q, want %q; file = %q", *reviewed, want, h.read("sub/intended.txt"))
	}
	*reviewed = nil
	if r := h.exec("git", "restore", "--staged", "sub"); r.err != nil || r.result.Status != 0 {
		t.Fatalf("restore index: %+v err=%v stderr=%q", r.result, r.err, r.stderr)
	}
	if want := []string{string(tools.FileChangeTargetIndex) + ":sub/intended.txt"}; !slices.Equal(*reviewed, want) {
		t.Fatalf("reviewed %q, want %q", *reviewed, want)
	}
	if got := h.git("ls-files", "sub"); got != "sub/b.txt\n" {
		t.Errorf("index = %q", got)
	}
}

func TestRestoreReadsAFileMarkedUnchangedAndLeavesSubmodules(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.git("reset", "-q", "--hard")
	commit := strings.TrimSpace(h.git("rev-parse", "HEAD"))
	h.git("update-index", "--add", "--cacheinfo", "160000,"+commit+",sub/module")
	h.git("commit", "-q", "-m", "submodule")
	h.write("sub/module/work.txt", "inside\n")
	h.git("update-index", "--assume-unchanged", "sub/b.txt")
	h.write("sub/b.txt", "edited\n")
	h.write("a.txt", "edited\n")
	reviewed := h.reviewed()
	if r := h.exec("git", "restore", "-s", "HEAD", ".", "sub/b.txt"); r.err != nil || r.result.Status != 0 {
		t.Fatalf("restore: %+v err=%v stderr=%q", r.result, r.err, r.stderr)
	}
	if want := []string{":a.txt", ":sub/b.txt"}; !slices.Equal(*reviewed, want) {
		t.Errorf("reviewed %q, want %q", *reviewed, want)
	}
	if h.read("sub/b.txt") != "bee\n" || h.read("sub/module/work.txt") != "inside\n" {
		t.Error("the named file did not come back or the submodule changed")
	}
}

func TestRestoreRefusesWhatGitCannotRestore(t *testing.T) {
	t.Parallel()
	for name, argv := range map[string][]string{
		"unknown source":   {"-s", "no-such-commit", "sub"},
		"range":            {"-s", "v1..HEAD", "sub"},
		"untracked folder": {"-s", "HEAD", "sub", "fresh"},
		"untracked file":   {"new.txt"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			h.write("fresh/only.txt", "untracked\n")
			h.write("sub/b.txt", "edited\n")
			reviewed := h.reviewed()
			r := h.exec(append([]string{"git", "restore"}, argv...)...)
			if r.err != nil || r.result.Status != 128 || r.result.EffectCertainty != toolcontract.EffectNone {
				t.Fatalf("restore: %+v err=%v stderr=%q", r.result, r.err, r.stderr)
			}
			if len(*reviewed) != 0 || h.read("sub/b.txt") != "edited\n" {
				t.Errorf("a refused restore reviewed %q, file = %q", *reviewed, h.read("sub/b.txt"))
			}
		})
	}
}
