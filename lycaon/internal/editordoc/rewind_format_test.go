package editordoc

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/projectsource"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/sourcerewind"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/pkg/api"
)

// changedFile is a file that turns of two chats and a person change one after
// another, each on a line of its own.
type changedFile struct {
	agentFixture
	rewind  *sourcerewind.Service
	write   func(lines []string, format string) string
	lines   []string
	format  string
	anchors map[string][]string
}

const (
	undoneChat = "chat-1"
	stayChat   = "chat-2"
	person     = "person"
)

type fileChange struct{ by, format string }

func newChangedFile(t *testing.T, format string, write func([]string, string) string) *changedFile {
	t.Helper()
	lines := []string{"one", "two", "three", "four", "kept"}
	f, ledger := newLedgerAgentFixture(t, map[string]string{"a.txt": write(lines, format)})
	for _, chat := range []string{undoneChat, stayChat} {
		testdbseed.InsertSession(t, f.store.db, chat, f.project.ID)
	}
	return &changedFile{agentFixture: f, write: write, lines: lines, format: format, anchors: map[string][]string{},
		rewind: &sourcerewind.Service{Planner: ledger.Comparisons, Mutations: projectsource.NewSourceMutationService(f.store.db, ledger), Documents: f.service}}
}

func (c *changedFile) turn(t *testing.T, chat string) int {
	t.Helper()
	anchor := uuid.NewString()
	sessions := sessionstore.NewSQL(c.store.db.(db.ReadHandle))
	testutil.FailErr(t, "append ask", sessions.Transcript.AppendMessages(t.Context(), chat, api.Message{ID: anchor, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "change a line"}))
	c.anchors[chat] = append(c.anchors[chat], anchor)
	return len(c.anchors[chat])
}

// change writes one line and leaves the file in the change's format.
func (c *changedFile) change(t *testing.T, line int, change fileChange) {
	t.Helper()
	ctx, d := t.Context(), c.open(t, "a.txt")
	if change.by == person && change.format != c.format {
		c.agentFixture.write(t, "a.txt", c.write(c.lines, change.format))
		testutil.FailErr(t, "observe the converted file", c.service.ObserveExternal(ctx, c.project, nil))
		d = c.open(t, "a.txt")
	}
	c.format = change.format
	c.lines[line] += " by " + change.by
	if change.by == person {
		d, err := c.service.ReplaceSnapshot(ctx, d.ID, c.project.ID, SnapshotReplacement{DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: d.Revision},
			Content: strings.Join(c.lines, "\n") + "\n", EOL: d.EOL, MixedEOL: d.MixedEOL})
		testutil.FailErr(t, "type", err)
		_, err = c.service.Save(ctx, c.project, d.ID, "window", uuid.NewString(), "", 0, d.Revision)
		testutil.FailErr(t, "save", err)
	} else {
		text, detection, err := textfile.Decode([]byte(c.write(c.lines, change.format)), textfile.LimitsForRaw(projectsource.SourceWriteMaxBytes))
		testutil.FailErr(t, "decode the finished file", err)
		edit := agentEdit(d, text)
		edit.Encoding, edit.SessionID, edit.Turn = detection.Encoding, change.by, c.turn(t, change.by)
		result, err := c.service.ApplyAgentEdit(ctx, edit)
		testutil.FailErr(t, "agent change", err)
		if !result.Saved {
			t.Fatal("agent change did not reach disk")
		}
	}
	if got, want := c.disk(t, "a.txt"), c.write(c.lines, c.format); got != want {
		t.Fatalf("after %+v: file %q, want %q", change, got, want)
	}
}

func (c *changedFile) undo(t *testing.T) (*sourcerewind.Operation, error) {
	t.Helper()
	return c.rewind.Prepare(t.Context(), c.project, undoneChat, c.anchors[undoneChat])
}

// undone is the file without the undone turns' text, in format.
func (c *changedFile) undone(format string) string {
	lines := make([]string, len(c.lines))
	for i, line := range c.lines {
		lines[i] = strings.TrimSuffix(line, " by "+undoneChat)
	}
	return c.write(lines, format)
}

func (c *changedFile) wantUndone(t *testing.T, format string) *sourcerewind.Operation {
	t.Helper()
	plan, err := c.undo(t)
	testutil.FailErr(t, "preview the undo", err)
	if want := c.undone(format); len(plan.Files) != 1 || string(plan.Files[0].Target.Content) != want {
		var got []string
		for _, file := range plan.Files {
			got = append(got, string(file.Target.Content))
		}
		t.Fatalf("undo leaves %q, want %q", got, want)
	}
	return plan
}

func (c *changedFile) wantRefused(t *testing.T) {
	t.Helper()
	var blocked *sourceledger.RewindBlockedError
	if plan, err := c.undo(t); !errors.As(err, &blocked) {
		t.Fatalf("undone (%v) or failed otherwise: %v", plan != nil, err)
	}
}

// eachFormat runs a test with three line endings and with three encodings of
// the same text: the file's first, and two others.
func eachFormat(t *testing.T, run func(t *testing.T, first, second, third string, write func([]string, string) string)) {
	t.Run("line endings", func(t *testing.T) {
		run(t, "lf", "crlf", "mixed", func(lines []string, format string) string {
			if format == "mixed" {
				last := len(lines) - 1
				return strings.Join(lines[:last], "\n") + "\n" + lines[last] + "\r\n"
			}
			return textfile.SerializeEOL(strings.Join(lines, "\n")+"\n", format)
		})
	})
	t.Run("encoding", func(t *testing.T) {
		run(t, textfile.UTF8, textfile.UTF16LEBOM, textfile.UTF16BEBOM, func(lines []string, format string) string {
			raw, err := textfile.EncodeBounded(strings.Join(lines, "\n")+"\n", format, textfile.LimitsForRaw(projectsource.SourceWriteMaxBytes))
			testutil.FailErr(t, "encode", err)
			return string(raw)
		})
	})
}

// An undone change gives back its own change of the encoding or line endings,
// unless a later one that stays chose others.
func TestSourceRewindKeepsTheFormatThatChangesWhichStayChose(t *testing.T) {
	eachFormat(t, func(t *testing.T, first, second, third string, write func([]string, string) string) {
		for name, tc := range map[string]struct {
			changes []fileChange
			want    string
		}{
			"a person between undone turns":            {[]fileChange{{undoneChat, first}, {person, second}, {undoneChat, second}}, second},
			"a person after the last":                  {[]fileChange{{undoneChat, second}, {undoneChat, second}, {person, third}}, third},
			"a person changes it back":                 {[]fileChange{{undoneChat, second}, {person, first}, {undoneChat, first}}, first},
			"a person changes only text":               {[]fileChange{{undoneChat, second}, {person, second}, {undoneChat, third}}, first},
			"a turn that stays changes only text":      {[]fileChange{{undoneChat, second}, {stayChat, second}, {undoneChat, second}}, first},
			"a turn that stays chooses another":        {[]fileChange{{undoneChat, second}, {stayChat, third}, {undoneChat, third}}, third},
			"an undone turn changes a person's choice": {[]fileChange{{undoneChat, first}, {person, second}, {undoneChat, third}}, second},
		} {
			t.Run(name, func(t *testing.T) {
				f := newChangedFile(t, first, write)
				for line, change := range tc.changes {
					f.change(t, line, change)
				}
				f.wantUndone(t, tc.want)
			})
		}
	})
}

func (c *changedFile) apply(t *testing.T, plan *sourcerewind.Operation) {
	t.Helper()
	owner, err := c.store.people.HostOwner(t.Context())
	testutil.FailErr(t, "resolve the person", err)
	plan.PersonID = owner.ID
	testutil.FailErr(t, "undo", c.rewind.Apply(t.Context(), c.project, plan, func() error { return nil }))
}

// An earlier undo decides nothing: the format it went back to is still that of
// the turn undone now.
func TestSourceRewindAfterAnotherUndoGivesBackTheTurnsOwnFormat(t *testing.T) {
	eachFormat(t, func(t *testing.T, first, second, third string, write func([]string, string) string) {
		f := newChangedFile(t, first, write)
		f.change(t, 0, fileChange{undoneChat, second})
		f.change(t, 1, fileChange{person, second})
		f.change(t, 2, fileChange{stayChat, third})
		later, err := f.rewind.Prepare(t.Context(), f.project, stayChat, f.anchors[stayChat])
		testutil.FailErr(t, "preview the later turn's undo", err)
		f.apply(t, later)
		f.lines[2], f.format = strings.TrimSuffix(f.lines[2], " by "+stayChat), second
		f.wantUndone(t, first)
	})
}

// Taking an undo back writes the turn's text anew. Once somebody typed after
// that, the turn's own undo would leave its text standing.
func TestSourceRewindIsRefusedAfterARollbackAndLaterTyping(t *testing.T) {
	eachFormat(t, func(t *testing.T, first, second, _ string, write func([]string, string) string) {
		f := newChangedFile(t, first, write)
		f.change(t, 0, fileChange{undoneChat, second})
		f.change(t, 1, fileChange{person, second})
		plan := f.wantUndone(t, first)
		f.apply(t, plan)
		testutil.FailErr(t, "take the undo back", f.rewind.RollbackProject(t.Context(), f.project, plan, func() error { return nil }))
		f.wantUndone(t, first)
		f.change(t, 2, fileChange{person, second})
		f.wantRefused(t)
	})
}

// Where the ending of an unchanged line cannot be told, the undo is refused,
// while a save still writes the text.
func TestSourceRewindDoesNotGuessALineEnding(t *testing.T) {
	block := func(name string) []string {
		lines := make([]string, 150)
		for i := range lines {
			lines[i] = fmt.Sprintf("%s %d", name, i)
		}
		return lines
	}
	f := newChangedFile(t, "alternating", func(lines []string, _ string) string {
		var file strings.Builder
		for i, line := range lines {
			file.WriteString(line + []string{"\r\n", "\n"}[i%2])
		}
		return file.String()
	})
	repeated := strings.Split(strings.Repeat("same\n", 259)+"same", "\n")
	content := func(top, bottom string) []string {
		return append(append(append([]string{"first"}, block(top)...), repeated...), append(block(bottom), "last")...)
	}
	f.lines = content("top", "bottom")
	f.agentFixture.write(t, "a.txt", f.write(f.lines, ""))
	f.lines = content("new top", "new bottom")
	f.change(t, 0, fileChange{undoneChat, "alternating"})
	f.change(t, len(f.lines)-1, fileChange{person, "alternating"})
	f.wantRefused(t)
}
