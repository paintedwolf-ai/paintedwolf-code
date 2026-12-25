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

// An operation that stops on a conflict can be abandoned: what it wrote into a
// file comes from commits. Text a person then wrote there does not.
func TestAnInterruptedOperationKeepsFilesWithoutAUTF8Name(t *testing.T) {
	t.Parallel()
	const untouched, beside, across = "untouched", "beside", "across"
	operations := []struct {
		name         string
		start, abort []string
	}{
		{"merge", []string{"git", "merge", "incoming"}, []string{"git", "merge", "--abort"}},
		{"merge, then reset", []string{"git", "merge", "incoming"}, []string{"git", "reset", "--hard"}},
		{"cherry-pick", []string{"git", "cherry-pick", "incoming"}, []string{"git", "cherry-pick", "--abort"}},
		{"revert", []string{"git", "revert", "--no-edit", "undone"}, []string{"git", "revert", "--abort"}},
		{"rebase", []string{"git", "rebase", "upstream"}, []string{"git", "rebase", "--abort"}},
	}
	for _, op := range operations {
		for _, state := range []struct {
			name string
			// ours is what this side did to the lines the operation also reaches.
			ours    string
			written bool
		}{
			{"taken from the other side", untouched, false},
			{"merged from both sides", beside, false},
			{"in conflict itself", across, false},
			{"written by hand", untouched, true},
			{"resolved by hand", across, true},
		} {
			t.Run(op.name+"/"+state.name, func(t *testing.T) {
				t.Parallel()
				h := newHarness(t)
				h.clean()
				lines := func(first, last string) string { return first + "\n2\n3\n4\n5\n6\n7\n" + last + "\n" }
				commit := func(name, own, first, last string) {
					h.write("a.txt", own+"\n")
					h.write(latin1, lines(first, last))
					h.git("add", "-A")
					h.git("commit", "-q", "-m", name)
				}
				err := os.WriteFile(filepath.Join(h.root, latin1), nil, 0o644)
				if errors.Is(err, syscall.EILSEQ) {
					t.Skip("this file system stores only UTF-8 names")
				}
				testutil.FailErr(t, "write a file with a Latin-1 name", err)
				commit("first", "first", "1", "8")
				h.git("branch", "fork")
				// Each operation applies "other" where a.txt has moved on.
				h.git("switch", "-q", "-c", "incoming")
				commit("other", "other", "other", "8")
				h.git("switch", "-q", "-c", "current", "fork")
				change := func(name, first string) {
					last := "8"
					switch state.ours {
					case beside:
						last = "ours"
					case across:
						first = "ours"
					}
					commit(name, name, first, last)
				}
				switch op.name {
				case "revert":
					h.git("switch", "-q", "-c", "history", "fork")
					commit("undone", "undone", "undone", "8")
					h.git("tag", "undone")
					change("later", "undone")
				case "rebase":
					h.git("switch", "-q", "-c", "upstream")
					change("base", "1")
					h.git("switch", "-q", "incoming")
				default:
					change("ours", "1")
				}
				before, head := h.read(latin1), h.git("rev-parse", "HEAD")

				started := h.exec(op.start...)
				if started.err != nil || h.git("diff", "--name-only", "--diff-filter=U") == "" {
					t.Fatalf("the operation did not stop on a conflict: %+v, %v, %s", started.result, started.err, started.stderr)
				}
				if h.read(latin1) == before {
					t.Fatal("the operation left the file alone")
				}
				if state.written {
					h.write(latin1, "by hand\n")
				}
				got := h.exec(op.abort...)
				if state.written {
					got.refused(t, op.name, policycode.GitOperationPrecondition.String())
					if h.read(latin1) != "by hand\n" {
						t.Error("the file lost its text")
					}
					return
				}
				if got.err != nil || got.result.Status != 0 {
					t.Fatalf("result %+v, %v, %s", got.result, got.err, got.stderr)
				}
				if h.read(latin1) != before || h.git("rev-parse", "HEAD") != head || h.git("status", "--porcelain") != "" {
					t.Error("the operation was not taken back")
				}
			})
		}
	}
}
