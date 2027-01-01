//go:build darwin || linux

package toolhost

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

// usePython gives the commands the bundled Python, where the host has one.
func (u *unreadChange) usePython(t *testing.T, source string) {
	t.Helper()
	if strings.HasPrefix(source, "python3") {
		u.Runtime.PortablePython.(*portablePythonRunner).SetService(bundledPythonService(t))
	}
}

// unreadChange is a project whose session read a file, and what its last call
// reported.
type unreadChange struct {
	*programtest.Fixture
	ledger  *sourceledger.Store
	out     *tools.ToolInvocationOut
	windows openWindows
	docs    *stubEditorDocs
	// onRead runs when a command asks what the session last read of a file.
	onRead func(path string)
}

func (u *unreadChange) LastDeliveredSource(ctx context.Context, session, root, path string) (toolcontract.SourcePin, bool, error) {
	if u.onRead != nil {
		u.onRead(path)
	}
	return u.Fixture.LastDeliveredSource(ctx, session, root, path)
}

type openWindows []sourceledger.SessionWindow

func (w openWindows) OpenSessionWindows(string, string) []sourceledger.SessionWindow { return w }

func newUnreadChange(t *testing.T) *unreadChange {
	t.Helper()
	fixture, _, _, ledger := composedMutationEntry(t)
	u := &unreadChange{Fixture: fixture, ledger: ledger}
	configure := fixture.Configure
	fixture.Configure = func(tc *tools.ToolContext) {
		configure(tc)
		u.out = &tools.ToolInvocationOut{}
		tc.Effects.Out, tc.Source.History.Reads, tc.Source.History.Windows = u.out, u, u.windows
		if u.docs != nil {
			tc.Source.EditorDocuments = u.docs
		}
	}
	return u
}

func (u *unreadChange) write(t *testing.T, name, text string) {
	t.Helper()
	path := filepath.Join(u.Dir, name)
	testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(path), 0o755))
	testutil.FailErr(t, "write file", os.WriteFile(path, []byte(text), 0o644))
}

func (u *unreadChange) text(name string) string {
	content, err := os.ReadFile(filepath.Join(u.Dir, name))
	if err != nil {
		return "gone"
	}
	return string(content)
}

// record writes a file and its version in the history.
func (u *unreadChange) record(t *testing.T, name string, origin api.SourceChangeOrigin, session, before, after string) {
	t.Helper()
	u.write(t, name, after)
	in := sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: name, EntryKind: sourceledger.EntryKindFile},
		ProjectID:      testdbseed.DefaultProjectID, Op: api.SourceChangeOpCreate, Origin: origin, SessionID: session, ActorLabel: "Parser",
		After: []byte(after), TS: time.Now().UTC(),
	}
	if before != "" {
		in.Op, in.Before = api.SourceChangeOpWrite, []byte(before)
	}
	testutil.FailErr(t, "record version", u.ledger.Record(t.Context(), in))
}

func (u *unreadChange) run(t *testing.T, source string) command.ProgramOutcome {
	t.Helper()
	raw, err := u.Call(t, t.Context(), source)
	testutil.FailErr(t, "run program", err)
	return settledProgramOutcome(t, u.Fixture, raw)
}

// ran reports whether a program did what it was asked.
func ran(outcome command.ProgramOutcome) bool {
	return outcome.State == "completed" && outcome.Status == 0 && outcome.Refusal == nil
}

func (u *unreadChange) notice() map[string]any {
	return u.out.Facts.FeedbackFor(policycode.UnreadChangeReplaced).Details
}

const (
	readText   = "one\ntwo\nthree\n"
	personText = "one\nPERSON\nthree\n"
)

// takingCommands each take the whole content of notes.txt away.
var takingCommands = map[string]string{
	"redirect": "printf 'agent\\n' > notes.txt",
	"heredoc":  "cat > notes.txt <<'X'\nagent\nX",
	"tee":      "printf 'agent\\n' | tee notes.txt",
	"cp":       "cp other.txt notes.txt",
	"mv":       "mv other.txt notes.txt",
	"rm":       "rm notes.txt",
	"python":   "python3 -c \"open('notes.txt','w').write('agent\\n')\"",
	"unlink":   "python3 -c \"import os; os.remove('notes.txt')\"",
}

// A change that the session did not read and somebody else made stays, until
// the answer has shown it. Then the same command runs.
func TestACommandStopsBeforeItTakesAnUnreadChangeAway(t *testing.T) {
	for _, author := range []struct {
		name string
		make func(*testing.T, *unreadChange)
	}{
		{"saved on disk", func(t *testing.T, u *unreadChange) { u.write(t, "notes.txt", personText) }},
		{"person", func(t *testing.T, u *unreadChange) {
			u.record(t, "notes.txt", api.SourceChangeOriginUser, "", readText, personText)
		}},
		{"agent", func(t *testing.T, u *unreadChange) {
			testdbseed.InsertSession(t, u.Database, "another", testdbseed.DefaultProjectID)
			u.record(t, "notes.txt", api.SourceChangeOriginAgent, "another", readText, personText)
		}},
	} {
		for name, source := range takingCommands {
			if author.name != "saved on disk" && name != "redirect" && name != "rm" {
				continue
			}
			t.Run(author.name+"/"+name, func(t *testing.T) {
				u := newUnreadChange(t)
				u.usePython(t, source)
				u.record(t, "notes.txt", api.SourceChangeOriginExternal, "", "", readText)
				u.record(t, "other.txt", api.SourceChangeOriginExternal, "", "", "agent\n")
				u.run(t, "cat notes.txt")
				author.make(t, u)
				stopped := u.run(t, source)
				if stopped.Refusal == nil || stopped.Refusal.Code != policycode.FileChangeNotRead.String() || !strings.Contains(stopped.Refusal.Feedback, "\nPERSON") {
					t.Fatalf("the command did not show the change: %+v", stopped.Refusal)
				}
				if got := u.text("notes.txt"); got != personText {
					t.Fatalf("the change is gone: %q", got)
				}
				if again := u.run(t, source); !ran(again) {
					t.Fatalf("the same command did not run after the change was shown: %+v %+v", again, again.Refusal)
				}
				if got := u.text("notes.txt"); got == personText {
					t.Fatal("the same command changed nothing")
				}
			})
		}
	}
}

// Work on content that the session knows, or never knew, goes on as in any shell.
func TestKnownAndUnknownFilesAreReplacedInSilence(t *testing.T) {
	for _, state := range []struct{ name, first, source string }{
		{"read", "cat notes.txt", "printf 'agent\\n' > notes.txt"},
		{"never read", "true", "printf 'agent\\n' > notes.txt"},
		{"own edit after the reading", "cat notes.txt; sed -i s/two/2/ notes.txt", "printf 'agent\\n' > notes.txt"},
		{"own text", "printf 'mine\\n' > notes.txt", "rm notes.txt; printf 'agent\\n' > notes.txt"},
		{"own copy", "cp other.txt notes.txt", "printf 'agent\\n' > notes.txt"},
	} {
		t.Run(state.name, func(t *testing.T) {
			u := newUnreadChange(t)
			u.record(t, "notes.txt", api.SourceChangeOriginExternal, "", "", readText)
			u.record(t, "other.txt", api.SourceChangeOriginExternal, "", "", "other\n")
			u.run(t, state.first)
			if out := u.run(t, state.source); !ran(out) || u.text("notes.txt") != "agent\n" || u.notice() != nil {
				t.Fatalf("outcome %+v, refusal %+v, text %q, notice %v", out, out.Refusal, u.text("notes.txt"), u.notice())
			}
		})
	}
}

// Commands that change a part of a file keep a change that nobody read.
func TestEditsKeepAnUnreadChange(t *testing.T) {
	for name, source := range map[string]string{"sed": "sed -i s/one/uno/ notes.txt", "append": "printf 'four\\n' >> notes.txt"} {
		t.Run(name, func(t *testing.T) {
			u := newUnreadChange(t)
			u.record(t, "notes.txt", api.SourceChangeOriginExternal, "", "", readText)
			u.run(t, "cat notes.txt")
			u.write(t, "notes.txt", personText)
			if out := u.run(t, source); !ran(out) || !strings.Contains(u.text("notes.txt"), "PERSON") || u.notice() != nil {
				t.Fatalf("outcome %+v, text %q, notice %v", out, u.text("notes.txt"), u.notice())
			}
		})
	}
}

// A change that the command itself read, or that the session's own running
// program may have made, goes away with a notice that leads back to it.
func TestAReplacedUnreadChangeIsReported(t *testing.T) {
	for _, state := range []struct {
		name, source, author string
		windows              openWindows
	}{
		{name: "sort in place", source: "sort -o notes.txt notes.txt", author: "changed_outside"},
		{name: "python reads first", source: "python3 -c \"t=open('notes.txt').read(); open('notes.txt','w').write(t.lower())\"", author: "changed_outside"},
		{name: "own program runs", source: "printf 'agent\\n' > notes.txt", author: "changed_by_unknown", windows: openWindows{{}}},
	} {
		t.Run(state.name, func(t *testing.T) {
			u := newUnreadChange(t)
			u.usePython(t, state.source)
			u.record(t, "notes.txt", api.SourceChangeOriginExternal, "", "", readText)
			u.run(t, "cat notes.txt")
			u.write(t, "notes.txt", personText)
			u.windows = state.windows
			if out := u.run(t, state.source); !ran(out) {
				t.Fatalf("outcome %+v %+v", out, out.Refusal)
			}
			details := u.notice()
			kept, _ := details["earlier_content"].([]string)
			if by, _ := details[state.author].([]string); !slices.Equal(by, []string{"notes.txt"}) || len(kept) != 1 {
				t.Fatalf("notice %v", details)
			}
		})
	}
}

// A save that lands between two commands of one call is not read either.
func TestASaveBetweenTwoCommandsStopsTheSecond(t *testing.T) {
	u := newUnreadChange(t)
	u.record(t, "notes.txt", api.SourceChangeOriginExternal, "", "", readText)
	u.record(t, "first.txt", api.SourceChangeOriginExternal, "", "", "first\n")
	u.run(t, "cat notes.txt")
	u.onRead = func(path string) {
		if path == "first.txt" {
			u.write(t, "notes.txt", personText)
		}
	}
	out := u.run(t, "printf 'x\\n' > first.txt; printf 'agent\\n' > notes.txt")
	if out.Refusal == nil || out.Refusal.Code != policycode.FileChangeNotRead.String() || u.text("notes.txt") != personText || u.text("first.txt") != "x\n" {
		t.Fatalf("outcome %+v %+v, text %q", out, out.Refusal, u.text("notes.txt"))
	}
}

// Removing a folder is stopped by a change in any file that the session knows.
func TestAFolderRemovalStopsAtAnUnreadChange(t *testing.T) {
	u := newUnreadChange(t)
	for _, name := range []string{"src/a.txt", "src/deep/b.txt", "srcs/c.txt"} {
		u.record(t, name, api.SourceChangeOriginExternal, "", "", readText)
	}
	u.run(t, "cat src/deep/b.txt srcs/c.txt")
	u.write(t, "src/deep/b.txt", personText)
	u.write(t, "src/a.txt", personText)
	out := u.run(t, "rm -r src")
	if out.Refusal == nil || out.Refusal.Code != policycode.FileChangeNotRead.String() || u.text("src/deep/b.txt") != personText || u.text("src/a.txt") != personText {
		t.Fatalf("outcome %+v %+v", out, out.Refusal)
	}
	if again := u.run(t, "rm -r src"); !ran(again) || u.text("src/a.txt") != "gone" {
		t.Fatalf("outcome %+v %+v", again, again.Refusal)
	}
}

// The recorded edit of a copy or a move over a file holds the text from before.
func TestAReplacedFileKeepsItsTextInTheRecord(t *testing.T) {
	for _, name := range []string{"cp", "mv", "rm", "redirect"} {
		t.Run(name, func(t *testing.T) {
			u := newUnreadChange(t)
			u.record(t, "notes.txt", api.SourceChangeOriginExternal, "", "", readText)
			u.record(t, "other.txt", api.SourceChangeOriginExternal, "", "", "agent\n")
			if out := u.run(t, takingCommands[name]); !ran(out) {
				t.Fatalf("outcome %+v %+v", out, out.Refusal)
			}
			if !slices.ContainsFunc(u.out.FileEdits, func(edit api.FileEditSnapshot) bool { return edit.Before != nil && *edit.Before == readText }) {
				t.Fatalf("recorded edits %+v", u.out.FileEdits)
			}
		})
	}
}

// Text that the person types in an open document counts like a save: an edit
// keeps it, and a whole replacement stops until the session has seen it. A copy
// or a removal changes the file only, so the text stays in the document.
func TestTypedTextInAnOpenDocumentIsNotTakenAway(t *testing.T) {
	for name, source := range map[string]string{
		"edit": "sed -i s/one/uno/ notes.txt", "redirect": takingCommands["redirect"], "cp": takingCommands["cp"], "rm": takingCommands["rm"],
	} {
		t.Run(name, func(t *testing.T) {
			u := newUnreadChange(t)
			u.docs = newStubEditorDocs()
			u.record(t, "notes.txt", api.SourceChangeOriginExternal, "", "", readText)
			u.record(t, "other.txt", api.SourceChangeOriginExternal, "", "", "agent\n")
			u.docs.addOpen("r1", "notes.txt", filepath.Join(u.Dir, "notes.txt"), "doc", readText)
			u.run(t, "cat notes.txt")
			typed := u.docs.docs["r1/notes.txt"]
			typed.Text, typed.SHA256, typed.Revision = personText, textfile.SHA256([]byte(personText)), typed.Revision+1
			out := u.run(t, source)
			if name != "redirect" {
				if !ran(out) || !strings.Contains(u.docs.docByPath("r1", "notes.txt").Text, "PERSON") {
					t.Fatalf("outcome %+v %+v, document %q", out, out.Refusal, u.docs.docByPath("r1", "notes.txt").Text)
				}
				return
			}
			if out.Refusal == nil || out.Refusal.Code != policycode.FileChangeNotRead.String() || u.docs.docByPath("r1", "notes.txt").Text != personText {
				t.Fatalf("outcome %+v %+v, document %q", out, out.Refusal, u.docs.docByPath("r1", "notes.txt").Text)
			}
			if again := u.run(t, source); !ran(again) {
				t.Fatalf("the same command did not run after the text was shown: %+v %+v", again, again.Refusal)
			}
		})
	}
}
