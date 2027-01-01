package gitcmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// placeForms restore the file place, recorded in old and in the last commit.
var placeForms = [][]string{
	{"restore", "place"}, {"restore", "-s", "old", "-S", "-W", "place"}, {"checkout", "--", "place"}, {"checkout", "old", "--", "place"}, {"restore", "."},
}

func placeHarness(t *testing.T) *harness {
	h := newHarness(t)
	h.git("reset", "-q", "--hard")
	h.write("place", "a file\n")
	h.git("add", "-A")
	h.git("commit", "-q", "-m", "with the file")
	h.git("tag", "old")
	testutil.FailErr(t, "remove the file", os.Remove(filepath.Join(h.root, "place")))
	return h
}

// A folder where the source has a file goes as Git removes it, and the review
// shows each of its files first.
func TestRestoringAFileOverAFolderShowsWhatTheFolderHolds(t *testing.T) {
	t.Parallel()
	for _, args := range placeForms {
		for _, recorded := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s|recorded %v", strings.Join(args, " "), recorded), func(t *testing.T) {
				t.Parallel()
				if recorded && args[len(args)-2] != "old" && args[len(args)-2] != "--" && args[len(args)-2] != "-W" {
					t.Skip("the index holds the folder, so it has no file to restore")
				}
				setup := func() *harness {
					h := placeHarness(t)
					h.write("place/deep/known.txt", "known\n")
					if recorded {
						h.git("rm", "-q", "--cached", "place")
						h.git("add", "place")
					}
					h.write(".git/info/exclude", "ignored.txt\n")
					h.write("place/typed.txt", "typed\n")
					h.write("place/deep/ignored.txt", "ignored\n")
					return h
				}
				want, got := setup(), setup()
				if _, stderr, code := want.direct(want.root, args...); code != 0 {
					t.Skipf("Git refuses this too: %s", stderr)
				}
				shown := map[string]string{}
				got.tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
					for _, change := range changes {
						if change.Preview.Target != tools.FileChangeTargetIndex {
							rel, err := filepath.Rel(got.root, change.Path)
							if err != nil {
								return err
							}
							shown[filepath.ToSlash(rel)] = change.Preview.Before
						}
					}
					return nil
				}
				if r := got.exec(append([]string{"git"}, args...)...); r.err != nil || r.result.Status != 0 {
					t.Fatalf("result: %+v, %v, %s", r.result, r.err, r.stderr)
				}
				for path, content := range map[string]string{"place/deep/known.txt": "known\n", "place/typed.txt": "typed\n", "place/deep/ignored.txt": "ignored\n"} {
					if shown[path] != content {
						t.Errorf("%s was shown as %q, want %q", path, shown[path], content)
					}
				}
				state := func(h *harness) string {
					return h.git("ls-files", "--stage") + h.git("status", "--porcelain", "-uall") + h.read("place")
				}
				if w, g := state(want), state(got); g != w {
					t.Fatalf("state:\n%s\nwant:\n%s", g, w)
				}
			})
		}
	}
}

// Git would delete a repository inside the folder and any number of files.
func TestRestoringAFileKeepsAFolderTheReviewCannotCover(t *testing.T) {
	t.Parallel()
	for reason, fill := range map[string]func(*harness){
		git.ReasonFolderHoldsRepository: func(h *harness) { h.git("init", "-q", "place/inner") },
		git.ReasonFolderHoldsManyFiles: func(h *harness) {
			for i := range git.DefaultGitRestoreMaxPaths {
				h.write(fmt.Sprintf("place/%02d.txt", i), "typed\n")
			}
		},
	} {
		for _, args := range placeForms {
			t.Run(reason+"|"+strings.Join(args, " "), func(t *testing.T) {
				t.Parallel()
				h := placeHarness(t)
				h.write("place/inner/own.txt", "typed\n")
				fill(h)
				reviewed := h.reviewed()
				r := h.exec(append([]string{"git"}, args...)...)
				reject := toolrejection.AsToolReject(r.err)
				if reject == nil || reject.Code != policycode.GitOperationPrecondition || reject.Data["reason"] != reason || reject.Data["git_replaced_folder"] != "place" {
					t.Fatalf("result = %+v, %v, want %s", r.result, r.err, reason)
				}
				if len(*reviewed) != 0 || h.read("place/inner/own.txt") != "typed\n" {
					t.Fatal("a refused restore went on")
				}
			})
		}
	}
}

// A restore moves a submodule's recorded commit, never the files in it.
func TestRestoringASubmoduleMovesItsRecordedCommit(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"restore", "--staged", "module"}, {"restore", "-S", "-W", "module"}, {"restore", "module"},
		{"restore", "-s", "before", "--staged", "module"}, {"restore", "-s", "before", "-S", "-W", "module"}, {"checkout", "HEAD", "--", "module"},
	} {
		for _, inPlace := range []string{"folder", "file"} {
			t.Run(strings.Join(args, " ")+"|"+inPlace, func(t *testing.T) {
				t.Parallel()
				setup := func() (h *harness, first, second string) {
					h = newHarness(t)
					h.git("reset", "-q", "--hard")
					h.git("tag", "before")
					first = strings.TrimSpace(h.git("rev-parse", "HEAD"))
					h.git("update-index", "--add", "--cacheinfo", "160000,"+first+",module")
					h.git("commit", "-q", "-m", "submodule")
					second = strings.TrimSpace(h.git("rev-parse", "HEAD"))
					h.git("update-index", "--cacheinfo", "160000,"+second+",module")
					if inPlace == "file" {
						h.write("module", "typed\n")
					} else {
						h.write("module/work.txt", "inside\n")
					}
					return h, first, second
				}
				want, _, _ := setup()
				got, _, second := setup()
				want.git(args...)
				shownFile, notes := false, ""
				got.tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
					for _, change := range changes {
						if change.Preview.Target == tools.FileChangeTargetIndex {
							notes += change.Preview.PreviewNote
						} else if change.Preview.Before == "typed\n" {
							shownFile = true
						}
					}
					return nil
				}
				if r := got.exec(append([]string{"git"}, args...)...); r.err != nil || r.result.Status != 0 {
					t.Fatalf("result: %+v, %v, %s", r.result, r.err, r.stderr)
				}
				state := func(h *harness) string {
					file, _ := h.lookup("module")
					inside, _ := h.lookup("module/work.txt")
					return h.git("ls-files", "--stage") + file + inside
				}
				if w, g := state(want), state(got); g != w {
					t.Fatalf("state:\n%s\nwant:\n%s", g, w)
				}
				if moved := !strings.Contains(got.git("ls-files", "--stage", "module"), second); moved != strings.Contains(notes, second) {
					t.Errorf("the recorded commit moved: %v, the review says %q", moved, notes)
				}
				if file, _ := got.lookup("module"); inPlace == "file" && file != "typed\n" && !shownFile {
					t.Error("the file in the submodule's place went without a review")
				}
			})
		}
	}
}
