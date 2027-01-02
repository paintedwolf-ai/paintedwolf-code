//go:build darwin || linux

package toolhost

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/policycode"
	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/pkg/api"
)

// headReader lets the file history observe what a Git command changes.
type headReader struct{}

func (headReader) HeadState(ctx context.Context, root string) gitstate.State {
	head, _, err := git.ResolveFullRef(ctx, root, "HEAD")
	if err != nil {
		return gitstate.State{Repo: gitstate.RepoUnreadable, Reason: err.Error()}
	}
	branch, _ := git.ReadBranch(root)
	return gitstate.State{Repo: gitstate.RepoPresent, HeadCommit: head, HeadRef: branch}
}

func (headReader) RefLogHead(context.Context, string, int) ([]gitstate.RefLogEntry, error) {
	return nil, nil
}

func newCommittedUnreadChange(t *testing.T) *unreadChange {
	t.Helper()
	gittestsetup.Enable()
	u := newUnreadChange(t)
	u.ledger.Git.SetGitReader(headReader{})
	gittest.Init(t, u.Dir)
	u.record(t, "notes.txt", api.SourceChangeOriginExternal, "", "", readText)
	gittest.Run(t, u.Dir, "add", "notes.txt")
	gittest.Run(t, u.Dir, "commit", "-q", "-m", "start")
	return u
}

// Git keeps no copy of text that was never committed, so a Git command that
// discards it stops as every other command does, until the answer has shown it.
func TestAGitCommandStopsBeforeItDiscardsAnUnreadChange(t *testing.T) {
	for _, command := range []string{
		"git reset --hard", "git checkout -- notes.txt", "git restore notes.txt",
		"git restore --source=HEAD --staged --worktree notes.txt", "git clean -f",
		"git checkout -f", "git checkout --force HEAD", "git checkout -f first",
		"git switch --discard-changes first", "git switch -f first", "git clean -fx", "git clean -fX",
	} {
		t.Run(command, func(t *testing.T) {
			u := newCommittedUnreadChange(t)
			gittest.Run(t, u.Dir, "branch", "first")
			name, before := "notes.txt", readText
			if strings.HasPrefix(command, "git clean") {
				name = "new.txt"
				if command != "git clean -f" {
					info := filepath.Join(u.Dir, ".git", "info")
					testutil.FailErr(t, "create the folder", os.MkdirAll(info, 0o755))
					testutil.FailErr(t, "ignore the file", os.WriteFile(filepath.Join(info, "exclude"), []byte(name+"\n"), 0o600))
				}
				u.record(t, name, api.SourceChangeOriginExternal, "", "", readText)
			}
			u.run(t, "cat "+name)
			u.record(t, name, api.SourceChangeOriginUser, "", before, personText)
			stopped := u.run(t, command)
			if stopped.Refusal == nil || stopped.Refusal.Code != policycode.FileChangeNotRead.String() || !strings.Contains(stopped.Refusal.Feedback, "\nPERSON") || u.text(name) != personText {
				t.Fatalf("the command did not show the change: %+v, %+v, file %q", stopped, stopped.Refusal, u.text(name))
			}
			if again := u.run(t, command); !ran(again) || u.text(name) == personText {
				t.Fatalf("the same command did not run after the change was shown: %+v %+v, file %q", again, again.Refusal, u.text(name))
			}
		})
	}
}

// Text typed in an open document is saved before Git discards the file, so it
// goes too.
func TestAGitCommandStopsBeforeItDiscardsTypedText(t *testing.T) {
	for _, command := range []string{"git reset --hard", "git checkout -- notes.txt", "git restore notes.txt", "git checkout -f"} {
		t.Run(command, func(t *testing.T) {
			u := newCommittedUnreadChange(t)
			u.docs = newStubEditorDocs()
			u.docs.addOpen("r1", "notes.txt", filepath.Join(u.Dir, "notes.txt"), "doc", readText)
			u.run(t, "cat notes.txt")
			typed := u.docs.docs["r1/notes.txt"]
			typed.Text, typed.SHA256, typed.Revision, typed.IsItsFile = personText, textfile.SHA256([]byte(personText)), typed.Revision+1, false
			out := u.run(t, command)
			if out.Refusal == nil || out.Refusal.Code != policycode.FileChangeNotRead.String() || u.docs.docByPath("r1", "notes.txt").Text != personText {
				t.Fatalf("outcome %+v %+v, document %q", out, out.Refusal, u.docs.docByPath("r1", "notes.txt").Text)
			}
		})
	}
}

// Git removes a worktree with the files that it ignores and no commit holds.
func TestRemovingAWorktreeStopsAtAnUnreadIgnoredFile(t *testing.T) {
	u := newCommittedUnreadChange(t)
	info := filepath.Join(u.Dir, ".git", "info")
	testutil.FailErr(t, "create the folder", os.MkdirAll(info, 0o755))
	testutil.FailErr(t, "ignore the file", os.WriteFile(filepath.Join(info, "exclude"), []byte("local/\nwt/\n"), 0o600))
	gittest.Run(t, u.Dir, "worktree", "add", "-q", "-b", "side", "wt")
	u.record(t, "wt/local/new.txt", api.SourceChangeOriginExternal, "", "", readText)
	u.run(t, "cat wt/local/new.txt")
	u.record(t, "wt/local/new.txt", api.SourceChangeOriginUser, "", readText, personText)
	stopped := u.run(t, "git worktree remove wt")
	if stopped.Refusal == nil || stopped.Refusal.Code != policycode.FileChangeNotRead.String() || u.text("wt/local/new.txt") != personText {
		t.Fatalf("outcome %+v %+v, file %q", stopped, stopped.Refusal, u.text("wt/local/new.txt"))
	}
	if again := u.run(t, "git worktree remove wt"); !ran(again) || u.text("wt/local/new.txt") != "gone" {
		t.Fatalf("outcome %+v %+v, file %q", again, again.Refusal, u.text("wt/local/new.txt"))
	}
}

// What Git keeps is not lost: a stash holds the text, and a commit holds what
// another branch replaces.
func TestAGitCommandThatKeepsAnUnreadChangeRuns(t *testing.T) {
	for _, state := range []struct {
		name, command string
		committed     bool
	}{
		{name: "stash", command: "git stash"},
		{name: "other branch", command: "git checkout -q first", committed: true},
	} {
		t.Run(state.name, func(t *testing.T) {
			u := newCommittedUnreadChange(t)
			gittest.Run(t, u.Dir, "branch", "first")
			u.run(t, "cat notes.txt")
			u.record(t, "notes.txt", api.SourceChangeOriginUser, "", readText, personText)
			if state.committed {
				gittest.Run(t, u.Dir, "commit", "-q", "-am", "person")
			}
			if out := u.run(t, state.command); !ran(out) || u.text("notes.txt") != readText || u.notice() != nil {
				t.Fatalf("outcome %+v %+v, text %q, notice %v", out, out.Refusal, u.text("notes.txt"), u.notice())
			}
		})
	}
}

// A change that is no text cannot be shown, so the answer to the Git command
// names the file.
func TestAGitCommandReportsADiscardedChangeThatIsNoText(t *testing.T) {
	u := newCommittedUnreadChange(t)
	u.run(t, "cat notes.txt")
	u.record(t, "notes.txt", api.SourceChangeOriginUser, "", readText, "one\x00\xffPERSON")
	if out := u.run(t, "git reset --hard"); !ran(out) || u.text("notes.txt") != readText {
		t.Fatalf("outcome %+v %+v, text %q", out, out.Refusal, u.text("notes.txt"))
	}
	if files, _ := u.notice()["unread_replaced"].([]string); len(files) != 1 || files[0] != "notes.txt" {
		t.Fatalf("notice %v", u.notice())
	}
}

// What the session's own Git command put in a file is its own writing, also
// over a commit that the session never read.
func TestAFileThatItsOwnGitCommandRewroteIsReplacedInSilence(t *testing.T) {
	u := newCommittedUnreadChange(t)
	gittest.Run(t, u.Dir, "branch", "first")
	u.record(t, "notes.txt", api.SourceChangeOriginUser, "", readText, personText)
	gittest.Run(t, u.Dir, "commit", "-q", "-am", "person")
	u.run(t, "cat notes.txt")
	u.record(t, "notes.txt", api.SourceChangeOriginUser, "", personText, "later\n")
	gittest.Run(t, u.Dir, "commit", "-q", "-am", "later")
	for _, command := range []string{"git checkout -q first", "printf 'agent\\n' > notes.txt"} {
		if out := u.run(t, command); !ran(out) || u.notice() != nil {
			t.Fatalf("%s: outcome %+v %+v, notice %v", command, out, out.Refusal, u.notice())
		}
	}
}
