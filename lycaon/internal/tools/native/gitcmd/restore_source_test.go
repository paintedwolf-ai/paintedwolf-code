package gitcmd

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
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

// keptContent is a history that keeps each file but the withheld one.
type keptContent struct{ withheld string }

func (k keptContent) GitMutationContext(ctx context.Context, _ string, _ []sourceledger.RootSpec, _ sourceledger.Contributor) context.Context {
	return gitstate.WithContentKeeper(ctx, func(_ context.Context, _, path string) (bool, error) { return path != k.withheld, nil })
}

// An ignored file is replaced only if the review shows it and a rewind can
// return it.
func TestRestoreRefusesToLoseAnIgnoredFile(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		place  func(t *testing.T, path string)
		kept   keptContent
		reason git.RefusalReason
		// tracked files stood below the ignored one's place.
		tracked bool
	}{
		"folder": {reason: git.RefusedIgnoredFilesNotShown, place: func(t *testing.T, path string) {
			testutil.FailErr(t, "folder", os.MkdirAll(path, 0o755))
			testutil.FailErr(t, "write", os.WriteFile(filepath.Join(path, "private"), []byte("typed\n"), 0o600))
		}},
		"too large": {reason: git.RefusedIgnoredFilesTooLarge, place: func(t *testing.T, path string) {
			testutil.FailErr(t, "write", os.WriteFile(path, make([]byte, sourceblob.MaxRevisionContentBytes+1), 0o600))
		}},
		"withheld": {reason: git.RefusedIgnoredFilesNotKept, kept: keptContent{withheld: "sub/b.txt"}, place: func(t *testing.T, path string) {
			testutil.FailErr(t, "write", os.WriteFile(path, []byte("typed\n"), 0o600))
		}},
		"withheld in the folder's place": {reason: git.RefusedIgnoredFilesNotKept, kept: keptContent{withheld: "sub"}, tracked: true, place: func(t *testing.T, path string) {
			testutil.FailErr(t, "write", os.WriteFile(path, []byte("typed\n"), 0o600))
		}},
		"unreadable": {reason: git.RefusedIgnoredFilesUnreadable, place: func(t *testing.T, path string) {
			if os.Geteuid() == 0 {
				t.Skip("root reads every file")
			}
			testutil.FailErr(t, "write", os.WriteFile(path, []byte("typed\n"), 0o000))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			h.git("reset", "-q", "--hard")
			name := "sub"
			if !tc.tracked {
				name = "sub/b.txt"
				h.git("rm", "-q", "--cached", name)
			}
			h.write(".git/info/exclude", "/"+name+"\n")
			target := filepath.Join(h.root, filepath.FromSlash(name))
			testutil.FailErr(t, "make room", os.RemoveAll(target))
			tc.place(t, target)
			before, err := os.Lstat(target)
			testutil.FailErr(t, "read what is in the way", err)
			h.tc.Source.GitMutations = tc.kept
			reviewed := h.reviewed()
			r := h.exec("git", "restore", "-s", "HEAD", "sub/b.txt")
			reject := toolrejection.AsToolReject(r.err)
			if reject == nil || reject.Data["reason"] != string(tc.reason) || len(*reviewed) != 0 {
				t.Fatalf("restore: %+v err=%v, reviewed %q, want %s", r.result, r.err, *reviewed, tc.reason)
			}
			if after, err := os.Lstat(target); err != nil || !os.SameFile(before, after) || before.ModTime() != after.ModTime() {
				t.Fatalf("a refused restore changed the file: %v", err)
			}
		})
	}
}

// Git removes a file or link that stands where a restored folder belongs.
func TestRestoreReviewsWhatStandsInTheFoldersPlace(t *testing.T) {
	t.Parallel()
	const deleted, unlinked = string(api.SourceChangeOpDelete), "delete symbolic link"
	for _, tc := range []struct {
		name, ignored     string
		argv              []string
		back              string
		operation, before string
		// shallow leaves the folder with files of its own only.
		shallow bool
	}{
		{name: "untracked over files", shallow: true, argv: []string{"restore", "sub"}, back: "sub/b.txt", operation: deleted, before: "typed\n"},
		{name: "ignored over files", shallow: true, ignored: "/sub\n", argv: []string{"restore", "sub"}, back: "sub/b.txt", operation: deleted, before: "typed\n"},
		{name: "link over files", shallow: true, argv: []string{"restore", "sub"}, back: "sub/b.txt", operation: unlinked, before: "a.txt"},
		{name: "untracked", argv: []string{"restore", "sub"}, back: "sub/deep/c.txt", operation: deleted, before: "typed\n"},
		{name: "one file", argv: []string{"restore", "sub/b.txt"}, back: "sub/b.txt", operation: deleted, before: "typed\n"},
		{name: "everything", argv: []string{"restore", "-s", "HEAD", "."}, back: "sub/deep/c.txt", operation: deleted, before: "typed\n"},
		{name: "ignored", ignored: "/sub\n", argv: []string{"restore", "sub"}, back: "sub/deep/c.txt", operation: deleted, before: "typed\n"},
		{name: "link", argv: []string{"restore", "sub"}, back: "sub/deep/c.txt", operation: unlinked, before: "a.txt"},
		{name: "folder below", argv: []string{"restore", "sub/deep"}, back: "sub/deep/c.txt", operation: deleted, before: "typed\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			h.git("reset", "-q", "--hard")
			if !tc.shallow {
				h.write("sub/deep/c.txt", "sea\n")
				h.git("add", "-A")
				h.git("commit", "-q", "-m", "two folders")
			}
			h.git("mv", "sub", "elsewhere")
			if tc.operation == unlinked {
				testutil.FailErr(t, "link", os.Symlink("a.txt", filepath.Join(h.root, "sub")))
			} else {
				h.write("sub", "typed\n")
			}
			h.git("reset", "-q")
			h.write(".gitignore", tc.ignored)
			h.tc.Source.GitMutations = keptContent{}
			var shown []tools.FileChange
			h.tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
				for _, change := range changes {
					if change.Path == filepath.Join(h.root, "sub") {
						shown = append(shown, change)
					}
				}
				return nil
			}
			r := h.exec(append([]string{"git"}, tc.argv...)...)
			if r.err != nil || r.result.Status != 0 || h.absent(tc.back) {
				t.Fatalf("restore: %+v err=%v stderr=%q", r.result, r.err, r.stderr)
			}
			if len(shown) != 1 || shown[0].Preview.Operation != tc.operation || shown[0].Preview.Before != tc.before {
				t.Fatalf("shown in the folder's place: %+v", shown)
			}
		})
	}
}

// Git itself deletes or empties a file recorded with git add -N.
func TestIntendedFileIsKeptOrReviewed(t *testing.T) {
	t.Parallel()
	index := string(tools.FileChangeTargetIndex) + ":sub/intended.txt"
	for _, tc := range []struct {
		argv []string
		// kept: the restore leaves the file alone.
		kept bool
		want string
	}{
		{argv: []string{"restore", "sub"}, kept: true},
		{argv: []string{"restore", "sub/intended.txt"}, kept: true},
		{argv: []string{"restore", "--staged", "sub"}, kept: true, want: index},
		{argv: []string{"restore", "-s", "HEAD", "sub"}, want: ":sub/intended.txt"},
		{argv: []string{"checkout", "--", "sub"}},
		{argv: []string{"checkout", "HEAD", "--", "sub"}},
		{argv: []string{"reset", "--", "sub"}, kept: true},
		{argv: []string{"reset", "--hard"}},
		{argv: []string{"stash"}},
		{argv: []string{"switch", "topic"}},
		{argv: []string{"clean", "-fd"}},
	} {
		t.Run(strings.Join(tc.argv, " "), func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			h.git("reset", "-q", "--hard")
			h.write("sub/intended.txt", "typed\n")
			h.git("add", "-N", "sub/intended.txt")
			h.write("sub/b.txt", "edited\n")
			reviewed := h.reviewed()
			r := h.exec(append([]string{"git"}, tc.argv...)...)
			content, exists := h.lookup("sub/intended.txt")
			kept := exists && content == "typed\n"
			t.Logf("status %d, err %v, kept %v, reviewed %q", r.result.Status, r.err, kept, *reviewed)
			if !kept && !slices.Contains(*reviewed, ":sub/intended.txt") {
				t.Fatal("the file was lost without a review")
			}
			if tc.kept && (!kept || r.err != nil || r.result.Status != 0) {
				t.Fatalf("status %d, err %v, stderr %q", r.result.Status, r.err, r.stderr)
			}
			if tc.want != "" && !slices.Contains(*reviewed, tc.want) {
				t.Fatalf("the review lacks %q", tc.want)
			}
			if tc.argv[0] != "stash" || kept {
				return
			}
			if r := h.exec("git", "stash", "pop"); r.err != nil || r.result.Status != 0 || h.read("sub/intended.txt") != "typed\n" {
				t.Fatalf("stash pop: %+v err=%v stderr=%q", r.result, r.err, r.stderr)
			}
		})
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

// Checking out named paths replaces what stands there, as a restore does.
func TestCheckoutPathsKeepsOrReviewsWhatItReplaces(t *testing.T) {
	t.Parallel()
	for _, recorded := range []bool{true, false} {
		for _, kind := range []string{"untracked", "ignored", "link", "ignored link"} {
			for _, place := range []string{"sub", "sub/b.txt"} {
				for _, operand := range []string{"sub", "sub/b.txt", "."} {
					args := []string{"checkout", "old", "--", operand}
					name := strings.Join([]string{kind, place, strings.Join(args, " ")}, "|")
					if recorded {
						args = []string{"checkout", "--", operand}
						name = "recorded|" + strings.Join([]string{kind, place, strings.Join(args, " ")}, "|")
					}
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						h := newHarness(t)
						h.git("reset", "-q", "--hard")
						h.git("tag", "old")
						if !recorded {
							h.git("rm", "-q", "-r", "sub")
							h.git("commit", "-q", "-m", "without the folder")
						}
						testutil.FailErr(t, "clear", os.RemoveAll(filepath.Join(h.root, "sub")))
						if strings.HasPrefix(kind, "ignored") {
							h.write(".git/info/exclude", "/"+place+"\n")
						}
						target := filepath.Join(h.root, filepath.FromSlash(place))
						testutil.FailErr(t, "folder", os.MkdirAll(filepath.Dir(target), 0o755))
						content := "typed\n"
						if strings.HasSuffix(kind, "link") {
							content = "a.txt"
							testutil.FailErr(t, "link", os.Symlink(content, target))
						} else {
							testutil.FailErr(t, "write", os.WriteFile(target, []byte(content), 0o600))
						}
						shown := false
						h.tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
							for _, change := range changes {
								shown = shown || change.Path == target && change.Preview.Target != tools.FileChangeTargetIndex && change.Preview.Before == content
							}
							return nil
						}
						r := h.exec(append([]string{"git"}, args...)...)
						read := func(path string) (string, error) { raw, err := os.ReadFile(path); return string(raw), err }
						if strings.HasSuffix(kind, "link") {
							read = os.Readlink
						}
						after, err := read(target)
						kept := err == nil && after == content
						t.Logf("status %d, err %v, kept %v, shown %v", r.result.Status, r.err, kept, shown)
						if !kept && !shown {
							t.Fatal("removed or replaced without showing it")
						}
					})
				}
			}
		}
	}
}

// Restoring or checking out named paths leaves the index and the folder as Git does.
func TestRestoringPathsMatchesGit(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T) *harness {
		h := newHarness(t)
		h.git("reset", "-q", "--hard")
		for i := range git.DefaultGitRestoreMaxPaths + 5 {
			h.write(fmt.Sprintf("many/%02d.txt", i), "old\n")
		}
		h.write("place", "a file\n")
		h.git("add", "-A")
		h.git("commit", "-q", "-m", "old")
		h.git("tag", "old")
		for i := range git.DefaultGitRestoreMaxPaths + 5 {
			h.write(fmt.Sprintf("many/%02d.txt", i), "new\n")
		}
		h.write("many/added.txt", "added later\n")
		h.git("rm", "-q", "place")
		h.write("place/below.txt", "below\n")
		h.git("add", "-A")
		h.git("commit", "-q", "-m", "new")
		testutil.FailErr(t, "remove folder", os.RemoveAll(filepath.Join(h.root, "place")))
		h.write("many/00.txt", "edited\n")
		h.write("many/untracked.txt", "untracked\n")
		return h
	}
	state := func(t *testing.T, h *harness) string {
		return h.git("ls-files", "--stage") + h.git("status", "--porcelain", "-uall") + h.read("many/00.txt") + h.read("many/01.txt")
	}
	for _, args := range [][]string{
		{"checkout", "--", "many"}, {"checkout", "old", "--", "many"}, {"checkout", "old", "--", "place"}, {"checkout", "old", "--", "."},
		{"restore", "-s", "old", "-S", "-W", "--", "place"}, {"restore", "-s", "old", "--", "place"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			t.Parallel()
			want, got := setup(t), setup(t)
			want.git(args...)
			if r := got.exec(append([]string{"git"}, args...)...); r.err != nil || r.result.Status != 0 {
				t.Fatalf("result: %+v, %v, %s", r.result, r.err, r.stderr)
			}
			if w, g := state(t, want), state(t, got); g != w {
				t.Fatalf("state:\n%s\nwant:\n%s", g, w)
			}
		})
	}
}

// Git LFS content that is not local, or a conflict, is refused before a change.
func TestRestoringPathsRefusesWhatTheReviewCannotShow(t *testing.T) {
	t.Parallel()
	for reason, prepare := range map[string]func(h *harness){
		"lfs_content_missing": func(h *harness) {
			h.write(".gitattributes", "a.txt filter=lfs\n")
			h.write("a.txt", lfsPointerText("content\n"))
			h.git("add", "-A")
			h.git("commit", "-q", "-m", "stored in LFS")
		},
		"unresolved_conflicts": func(h *harness) {
			h.git("checkout", "-q", "-b", "other")
			h.write("a.txt", "theirs\n")
			h.git("commit", "-q", "-am", "theirs")
			h.git("checkout", "-q", "-")
			h.write("a.txt", "ours\n")
			h.git("commit", "-q", "-am", "ours")
			h.write(".git/MERGE_HEAD", h.git("rev-parse", "other"))
			h.git("read-tree", "-m", "other~1", "HEAD", "other")
		},
	} {
		for _, args := range [][]string{{"git", "restore", "a.txt"}, {"git", "checkout", "--", "a.txt"}, {"git", "checkout", "HEAD", "--", "a.txt"}} {
			t.Run(reason+"|"+strings.Join(args, " "), func(t *testing.T) {
				t.Parallel()
				h := newHarness(t)
				h.git("reset", "-q", "--hard")
				prepare(h)
				h.write("a.txt", "typed\n")
				r := h.exec(args...)
				reject := toolrejection.AsToolReject(r.err)
				if reject == nil || reject.Code != policycode.GitOperationPrecondition || reject.Data["reason"] != reason {
					t.Fatalf("result = %+v, %v, want %s", r.result, r.err, reason)
				}
				if got := h.read("a.txt"); got != "typed\n" {
					t.Fatalf("a.txt = %q", got)
				}
			})
		}
	}
}

func lfsPointerText(content string) string {
	return fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%x\nsize %d\n", sha256.Sum256([]byte(content)), len(content))
}

// Git LFS content in the repository's own storage comes back as content; a
// damaged copy of it does not.
func TestRestoringPathsWritesLocalLFSContent(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"git", "restore", "a.txt"}, {"git", "checkout", "--", "a.txt"}, {"git", "checkout", "HEAD", "--", "a.txt"}} {
		for stored, want := range map[string]string{"content\n": "content\n", "damaged\n": "typed\n"} {
			t.Run(strings.Join(args, " ")+"|"+strings.TrimSpace(stored), func(t *testing.T) {
				t.Parallel()
				h := newHarness(t)
				h.git("reset", "-q", "--hard")
				pointer := lfsPointerText("content\n")
				h.write("a.txt", pointer)
				h.git("add", "-A")
				h.git("commit", "-q", "-m", "stored in LFS")
				h.write(".gitattributes", "a.txt filter=lfs\n")
				oid := fmt.Sprintf("%x", sha256.Sum256([]byte("content\n")))
				h.write(filepath.Join(".git/lfs/objects", oid[:2], oid[2:4], oid), stored)
				h.write("a.txt", "typed\n")
				var shown string
				h.tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
					for _, change := range changes {
						if change.Preview.Target != tools.FileChangeTargetIndex {
							shown = change.Preview.After
						}
					}
					return nil
				}
				r := h.exec(args...)
				if want == "typed\n" {
					r.refused(t, "damaged content", policycode.GitOperationPrecondition.String())
				} else if r.err != nil || r.result.Status != 0 || shown != want {
					t.Fatalf("result = %+v, %v, %s; shown %q", r.result, r.err, r.stderr, shown)
				}
				if got := h.read("a.txt"); got != want {
					t.Fatalf("a.txt = %q, want %q", got, want)
				}
			})
		}
	}
}
