package gitcmd

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
)

// latin1 is a file name that is not UTF-8, as older systems wrote it.
const latin1 = "caf\xe9.txt"

// A file whose name is not UTF-8 is committed, stashed and restored like any
// other. A command is refused only when it would remove text nothing keeps.
func TestFilesWithoutAUTF8NameTakePartInEveryChange(t *testing.T) {
	t.Parallel()
	// edited leaves the text in the tree, committed and stashed in Git.
	const edited, committed, stashed, refused = "edited", "committed", "stashed", "refused"
	for _, tc := range []struct {
		name    string
		tracked bool
		words   []string
		want    string
	}{
		{"commit all", true, []string{"git", "commit", "-a", "-m", "all"}, committed},
		{"stash", true, []string{"git", "stash", "push"}, stashed},
		{"stash an untracked file", false, []string{"git", "stash", "push", "-u"}, stashed},
		{"stash without the untracked file", false, []string{"git", "stash", "push"}, edited},
		{"switch branch", true, []string{"git", "switch", "-c", "next"}, edited},
		{"restore another file", true, []string{"git", "restore", "a.txt"}, edited},
		{"unstage the folder", true, []string{"git", "restore", "--staged", "."}, edited},
		{"restore the folder", true, []string{"git", "restore", "."}, refused},
		{"reset", true, []string{"git", "reset", "--hard"}, refused},
		{"clean", false, []string{"git", "clean", "-f"}, refused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			h.clean()
			err := os.WriteFile(filepath.Join(h.root, latin1), []byte("first\n"), 0o644)
			if errors.Is(err, syscall.EILSEQ) {
				t.Skip("this file system stores only UTF-8 names")
			}
			testutil.FailErr(t, "write a file with a Latin-1 name", err)
			if tc.tracked {
				h.git("add", "--", latin1)
				h.git("commit", "-q", "-m", "track it")
				h.write(latin1, "second\n")
			}
			h.write("a.txt", "changed\n")
			text := h.read(latin1)

			got := h.exec(tc.words...)
			if tc.want == refused {
				got.refused(t, tc.name, policycode.GitOperationPrecondition.String())
			} else if got.err != nil || got.result.Status != 0 {
				t.Fatalf("result %+v, %v, %s", got.result, got.err, got.stderr)
			}
			held := map[string]string{committed: "HEAD:", stashed: "stash@{0}:"}[tc.want]
			if tc.want == stashed && !tc.tracked {
				held = "stash@{0}^3:"
			}
			if held == "" {
				if h.absent(latin1) || h.read(latin1) != text {
					t.Error("the file lost its text")
				}
			} else if h.git("show", held+latin1) != text {
				t.Errorf("%s does not hold the text", held)
			}
		})
	}
}
