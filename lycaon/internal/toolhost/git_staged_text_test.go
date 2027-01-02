//go:build darwin || linux

package toolhost

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/pkg/api"
)

const laterText = "one\ntwo\nthree\nLATER\n"

func (u *unreadChange) staged(t *testing.T, name string) string {
	t.Helper()
	if gittest.Run(t, u.Dir, "ls-files", "--", name) == "" {
		return "gone"
	}
	return gittest.Run(t, u.Dir, "show", ":"+name)
}

// stageOnly puts text in the index and leaves the file as it is.
func (u *unreadChange) stageOnly(t *testing.T, name, text string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "staged")
	testutil.FailErr(t, "write the staged text", os.WriteFile(path, []byte(text), 0o600))
	object := strings.TrimSpace(gittest.Run(t, u.Dir, "hash-object", "-w", "--no-filters", path))
	gittest.Run(t, u.Dir, "update-index", "--add", "--cacheinfo", "100644,"+object+","+name)
}

// Text that only the index holds goes with a command that unstages it. The
// command stops until it has shown that text, whatever the file holds.
func TestAGitCommandStopsBeforeItDiscardsUnreadStagedText(t *testing.T) {
	type state struct {
		file string
		// saved is set when the file once held the staged text.
		saved bool
	}
	states := []state{{readText, true}, {laterText, false}, {readText, false}, {laterText, true}}
	check := func(command string, at state) {
		t.Run(fmt.Sprintf("%s/committed=%t/saved=%t", command, at.file == readText, at.saved), func(t *testing.T) {
			u := newCommittedUnreadChange(t)
			u.record(t, "other.txt", api.SourceChangeOriginExternal, "", "", "other\n")
			gittest.Run(t, u.Dir, "add", "other.txt")
			gittest.Run(t, u.Dir, "commit", "-q", "-m", "other")
			gittest.Run(t, u.Dir, "branch", "first")
			u.run(t, "cat notes.txt other.txt")
			before := readText
			if at.saved {
				u.record(t, "notes.txt", api.SourceChangeOriginUser, "", readText, personText)
				gittest.Run(t, u.Dir, "add", "notes.txt")
				before = personText
			} else {
				u.stageOnly(t, "notes.txt", personText)
			}
			if at.file != before {
				u.record(t, "notes.txt", api.SourceChangeOriginUser, "", before, at.file)
			}
			u.run(t, "cat notes.txt")
			stopped := u.run(t, command)
			if stopped.Refusal == nil || stopped.Refusal.Code != policycode.FileChangeNotRead.String() || !strings.Contains(stopped.Refusal.Feedback, "\nPERSON") {
				t.Fatalf("the command did not show the staged text: %+v, %+v", stopped, stopped.Refusal)
			}
			if u.staged(t, "notes.txt") != personText || u.text("notes.txt") != at.file {
				t.Fatalf("the stopped command left %q staged and %q in the file", u.staged(t, "notes.txt"), u.text("notes.txt"))
			}
			if again := u.run(t, command); !ran(again) || u.staged(t, "notes.txt") == personText {
				t.Fatalf("the same command did not run after the text was shown: %+v %+v", again, again.Refusal)
			}
		})
	}
	for _, at := range states {
		check("git reset", at)
	}
	for i, command := range []string{
		"git reset -- notes.txt", "git reset --hard", "git restore --staged notes.txt",
		"git restore --staged --worktree notes.txt", "git checkout HEAD -- notes.txt", "git checkout -f", "git switch -f first",
		"git rm -f notes.txt", "git rm -f --cached notes.txt", "git mv -f other.txt notes.txt",
	} {
		check(command, states[i%len(states)])
	}
}

// stageOwnText stages text of the session and lets it write on.
func stageOwnText(t *testing.T, u *unreadChange) {
	t.Helper()
	for _, command := range []string{"printf 'agent\\n' > notes.txt", "git add notes.txt", "printf 'agent again\\n' > notes.txt"} {
		if out := u.run(t, command); !ran(out) {
			t.Fatalf("%s: %+v %+v", command, out, out.Refusal)
		}
	}
}

// Whatever command changes the index, staged text that neither HEAD nor the file
// holds is still there afterward, or the answer names the object that gives it
// back. Only a command that stages the saved file goes on without a stop.
func TestNoGitCommandLosesUnreadStagedTextInSilence(t *testing.T) {
	restaging := []string{
		"git add notes.txt", "git add .", "git add -A", "git add -u",
		"git commit -q -m x notes.txt", "git commit -q -m x .", "git commit -q -a -m x",
	}
	others := []string{
		"git reset -q", "git reset -q --hard", "git reset -q --soft HEAD", "git restore --staged notes.txt", "git restore notes.txt",
		"git checkout -- notes.txt", "git checkout HEAD -- notes.txt", "git checkout -f", "git switch -f first", "git stash",
		"git rm -f notes.txt", "git rm notes.txt", "git rm -f --cached notes.txt", "git mv -f other.txt notes.txt", "git mv other.txt notes.txt",
	}
	for _, command := range append(slices.Clone(restaging), others...) {
		for _, deleted := range []bool{false, true} {
			for _, read := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/deleted=%t/read=%t", command, deleted, read), func(t *testing.T) {
					u := newCommittedUnreadChange(t)
					testutil.FailErr(t, "write the other file", os.WriteFile(filepath.Join(u.Dir, "other.txt"), []byte("other\n"), 0o600))
					gittest.Run(t, u.Dir, "add", "other.txt")
					gittest.Run(t, u.Dir, "commit", "-q", "-m", "other")
					gittest.Run(t, u.Dir, "branch", "first")
					if read {
						u.run(t, "cat notes.txt")
					}
					u.stageOnly(t, "notes.txt", personText)
					object := strings.TrimSpace(gittest.Run(t, u.Dir, "rev-parse", ":notes.txt"))
					if deleted {
						testutil.FailErr(t, "delete the file", os.Remove(filepath.Join(u.Dir, "notes.txt")))
					} else {
						u.record(t, "notes.txt", api.SourceChangeOriginUser, "", readText, laterText)
					}
					out := u.run(t, command)
					if out.Refusal != nil && out.Refusal.Code == policycode.FileChangeNotRead.String() {
						if slices.Contains(restaging, command) && !deleted {
							t.Fatalf("ordinary staging stopped: %+v", out.Refusal)
						}
						shown := strings.Contains(out.Refusal.Feedback, "PERSON") || !deleted && read && strings.Contains(out.Refusal.Feedback, "LATER")
						if u.staged(t, "notes.txt") != personText || !shown {
							t.Fatalf("staged %q after %+v", u.staged(t, "notes.txt"), out.Refusal)
						}
						return
					}
					objects, _ := u.notice()["staged_text_objects"].([]string)
					held := u.staged(t, "notes.txt") == personText || u.text("notes.txt") == personText || command == "git stash"
					if !held && !slices.Contains(objects, object) {
						t.Fatalf("the text is gone in silence: %+v %+v, notice %v", out, out.Refusal, u.notice())
					}
				})
			}
		}
	}
}

// A command whose effect on the index cannot be looked up says so.
func TestAGitCommandSaysThatItCouldNotLookAtTheIndex(t *testing.T) {
	u := newCommittedUnreadChange(t)
	u.stageOnly(t, "notes.txt", "one\x00\xffPERSON")
	_, err := u.Invoke(t, t.Context(), "command", map[string]any{}, func(ctx context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		settle, err := (native.GitMutations{Boundary: u.Boundary}).CheckUnstaging(ctx, tc, u.Dir, []string{"notes.txt"})
		if err != nil {
			return "", err
		}
		cancel()
		settle()
		return "", nil
	})
	testutil.FailErr(t, "check the staged text", err)
	details := u.notice()
	if files, _ := details["unread_staged_unknown"].([]string); !slices.Equal(files, []string{"notes.txt"}) || details["staged_text_objects"] == nil {
		t.Fatalf("notice %v", details)
	}
}

// Where the file and the index hold different unread text, each is shown once.
func TestAGitCommandShowsUnreadStagedAndSavedText(t *testing.T) {
	u := newCommittedUnreadChange(t)
	u.run(t, "cat notes.txt")
	u.record(t, "notes.txt", api.SourceChangeOriginUser, "", readText, personText)
	gittest.Run(t, u.Dir, "add", "notes.txt")
	u.record(t, "notes.txt", api.SourceChangeOriginUser, "", personText, laterText)
	const command = "git restore --staged --worktree notes.txt"
	var shown strings.Builder
	for range 2 {
		stopped := u.run(t, command)
		if stopped.Refusal == nil || u.staged(t, "notes.txt") != personText || u.text("notes.txt") != laterText {
			t.Fatalf("outcome %+v %+v after %q", stopped, stopped.Refusal, shown.String())
		}
		shown.WriteString(stopped.Refusal.Feedback)
	}
	if !strings.Contains(shown.String(), "\nPERSON") || !strings.Contains(shown.String(), "LATER") {
		t.Fatalf("shown %q", shown.String())
	}
	if out := u.run(t, command); !ran(out) || u.text("notes.txt") != readText {
		t.Fatalf("outcome %+v %+v, file %q", out, out.Refusal, u.text("notes.txt"))
	}
}

// Nothing is lost when the file, a stash or the session still has the text.
func TestAGitCommandUnstagesKnownTextInSilence(t *testing.T) {
	for _, state := range []struct {
		name, command string
		make          func(*testing.T, *unreadChange)
	}{
		{"in the file", "git reset", func(t *testing.T, u *unreadChange) {
			u.record(t, "notes.txt", api.SourceChangeOriginUser, "", readText, personText)
			gittest.Run(t, u.Dir, "add", "notes.txt")
		}},
		{"in the file, one path", "git restore --staged notes.txt", func(t *testing.T, u *unreadChange) {
			u.record(t, "notes.txt", api.SourceChangeOriginUser, "", readText, personText)
			gittest.Run(t, u.Dir, "add", "notes.txt")
		}},
		{"in a stash", "git stash", func(t *testing.T, u *unreadChange) {
			u.stageOnly(t, "notes.txt", personText)
		}},
		{"read before", "git reset --hard", func(t *testing.T, u *unreadChange) {
			u.record(t, "notes.txt", api.SourceChangeOriginUser, "", readText, personText)
			gittest.Run(t, u.Dir, "add", "notes.txt")
			u.run(t, "cat notes.txt")
			u.record(t, "notes.txt", api.SourceChangeOriginUser, "", personText, laterText)
			u.run(t, "cat notes.txt")
		}},
		{"its own text", "git reset", stageOwnText},
		{"its own text, added again", "git add notes.txt", stageOwnText},
		{"its own text, all added again", "git add -A", stageOwnText},
		{"its own text, committed", "git commit -q -m own", stageOwnText},
		{"its own text, all committed", "git commit -q -a -m own", stageOwnText},
		{"its own text, the file committed", "git commit -q -m own notes.txt", stageOwnText},
		{"its own text, gone from the disk", "git add -A", func(t *testing.T, u *unreadChange) {
			stageOwnText(t, u)
			u.run(t, "rm notes.txt")
		}},
	} {
		t.Run(state.name, func(t *testing.T) {
			u := newCommittedUnreadChange(t)
			u.run(t, "cat notes.txt")
			state.make(t, u)
			if out := u.run(t, state.command); !ran(out) || u.notice() != nil {
				t.Fatalf("outcome %+v %+v, notice %v", out, out.Refusal, u.notice())
			}
		})
	}
}

// Staged text that cannot be shown goes, and the answer names the object from
// which Git still gives it back.
func TestAGitCommandNamesTheStagedTextItTook(t *testing.T) {
	const picture = "one\x00\xffPERSON"
	u := newCommittedUnreadChange(t)
	u.run(t, "cat notes.txt")
	u.stageOnly(t, "notes.txt", picture)
	if out := u.run(t, "git reset --hard"); !ran(out) || u.staged(t, "notes.txt") != readText {
		t.Fatalf("outcome %+v %+v, staged %q", out, out.Refusal, u.staged(t, "notes.txt"))
	}
	notice := u.notice()
	files, _ := notice["unread_unstaged"].([]string)
	objects, _ := notice["staged_text_objects"].([]string)
	if !slices.Equal(files, []string{"notes.txt"}) || len(objects) != 1 {
		t.Fatalf("notice %v", notice)
	}
	if kept := gittest.Run(t, u.Dir, "cat-file", "-p", objects[0]); kept != picture {
		t.Fatalf("Git keeps %q", kept)
	}
}
