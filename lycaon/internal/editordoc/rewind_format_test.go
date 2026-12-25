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

func (c *changedFile) document(t *testing.T) *Document {
	t.Helper()
	named := ""
	if c.format == textfile.UTF16LE {
		named = c.format
	}
	d, err := c.service.Open(t.Context(), c.project, "a.txt", c.rootID, named, "", nil)
	testutil.FailErr(t, "open the file", err)
	return d
}

// change writes one line and leaves the file in the change's format.
func (c *changedFile) change(t *testing.T, line int, change fileChange) {
	t.Helper()
	ctx, d := t.Context(), c.document(t)
	if change.by == person && change.format != c.format {
		c.agentFixture.write(t, "a.txt", c.write(c.lines, change.format))
		testutil.FailErr(t, "observe the converted file", c.service.ObserveExternal(ctx, c.project, nil))
		d = c.document(t)
	}
	c.format = change.format
	if line == len(c.lines) {
		c.lines = append(c.lines, "added")
	}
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
	var lines []string
	for _, line := range c.lines {
		if line != "added by "+undoneChat {
			lines = append(lines, strings.TrimSuffix(line, " by "+undoneChat))
		}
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

func (c *changedFile) wantRefused(t *testing.T, code string) {
	t.Helper()
	var blocked *sourceledger.RewindBlockedError
	if plan, err := c.undo(t); !errors.As(err, &blocked) {
		t.Fatalf("undone (%v) or failed otherwise: %v", plan != nil, err)
	}
	if blocked.Issues[0].Code != code {
		t.Fatalf("refused for %+v, want %s", blocked.Issues, code)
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
	t.Run("encoding", func(t *testing.T) { run(t, textfile.UTF8, textfile.UTF16LEBOM, textfile.UTF16BEBOM, inEncoding(t)) })
}

// inEncoding writes a file whose format is its encoding.
func inEncoding(t *testing.T) func(lines []string, format string) string {
	return func(lines []string, format string) string {
		raw, err := textfile.EncodeBounded(strings.Join(lines, "\n")+"\n", format, textfile.LimitsForRaw(projectsource.SourceWriteMaxBytes))
		testutil.FailErr(t, "encode", err)
		return string(raw)
	}
}

// An undone change gives back its own change of the encoding or line endings,
// unless a later one that stays chose others.
func TestSourceRewindKeepsTheFormatThatChangesWhichStayChose(t *testing.T) {
	eachFormat(t, func(t *testing.T, first, second, third string, write func([]string, string) string) {
		for name, tc := range map[string]struct {
			changes []fileChange
			want    string
			// ownLine says that the mixed file kept a line as the undone turn left it.
			ownLine bool
		}{
			"a person between undone turns":            {[]fileChange{{undoneChat, first}, {person, second}, {undoneChat, second}}, second, false},
			"a person after the last":                  {[]fileChange{{undoneChat, second}, {undoneChat, second}, {person, third}}, third, true},
			"a person changes it back":                 {[]fileChange{{undoneChat, second}, {person, first}, {undoneChat, first}}, first, false},
			"a person changes only text":               {[]fileChange{{undoneChat, second}, {person, second}, {undoneChat, third}}, first, false},
			"a turn that stays changes only text":      {[]fileChange{{undoneChat, second}, {stayChat, second}, {undoneChat, second}}, first, false},
			"a turn that stays chooses another":        {[]fileChange{{undoneChat, second}, {stayChat, third}, {undoneChat, third}}, third, true},
			"an undone turn changes a person's choice": {[]fileChange{{undoneChat, first}, {person, second}, {undoneChat, third}}, second, false},
		} {
			t.Run(name, func(t *testing.T) {
				f := newChangedFile(t, first, write)
				for line, change := range tc.changes {
					f.change(t, line, change)
				}
				if tc.ownLine && third == "mixed" {
					tc.want = first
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

// An earlier undo decides nothing, wherever the turn that it took back stood: the
// format it went back to is still that of whoever chose it.
func TestSourceRewindAfterAnotherUndoGivesBackTheTurnsOwnFormat(t *testing.T) {
	eachFormat(t, func(t *testing.T, first, second, third string, write func([]string, string) string) {
		for name, tc := range map[string]struct {
			changes []fileChange
			// earlier is what the undo of the other chat's turn left.
			earlier string
		}{
			"of a later turn":    {[]fileChange{{undoneChat, second}, {person, second}, {stayChat, third}}, second},
			"of an earlier turn": {[]fileChange{{stayChat, second}, {undoneChat, second}, {person, second}}, first},
		} {
			t.Run(name, func(t *testing.T) {
				f := newChangedFile(t, first, write)
				for line, change := range tc.changes {
					f.change(t, line, change)
				}
				other, err := f.rewind.Prepare(t.Context(), f.project, stayChat, f.anchors[stayChat])
				testutil.FailErr(t, "preview the other turn's undo", err)
				f.apply(t, other)
				for i, line := range f.lines {
					f.lines[i] = strings.TrimSuffix(line, " by "+stayChat)
				}
				f.format = tc.earlier
				if got, want := f.disk(t, "a.txt"), write(f.lines, tc.earlier); got != want {
					t.Fatalf("the other undo left %q, want %q", got, want)
				}
				f.wantUndone(t, first)
			})
		}
	})
}

// eachLineEnding writes a file whose format names the ending of every line, l
// for LF and c for CRLF.
func eachLineEnding(lines []string, format string) string {
	var file strings.Builder
	for i, line := range lines {
		file.WriteString(line + map[byte]string{'l': "\n", 'c': "\r\n"}[format[i]])
	}
	return file.String()
}

// An undo gives a line back the ending it had, and leaves the others theirs.
func TestSourceRewindGivesEachLineBackItsOwnEnding(t *testing.T) {
	type lineChange struct {
		line int
		fileChange
	}
	for name, tc := range map[string]struct {
		first   string
		changes []lineChange
		want    string
	}{
		"another chat adds an ending of its own": {"lllll", []lineChange{{5, fileChange{undoneChat, "lllllc"}}, {6, fileChange{stayChat, "lllllcc"}}}, "lllllc"},
		"some endings of a mixed file":           {"lclcl", []lineChange{{0, fileChange{undoneChat, "lclll"}}, {4, fileChange{person, "lclll"}}}, "lclcl"},
		"a mixed file made one":                  {"lclcl", []lineChange{{0, fileChange{undoneChat, "lllll"}}, {5, fileChange{stayChat, "lllllc"}}}, "lclclc"},
		"a line added to a converted file":       {"lllll", []lineChange{{0, fileChange{undoneChat, "ccccc"}}, {5, fileChange{stayChat, "cccccc"}}}, "llllll"},
		"a line added to a file made one":        {"lclcl", []lineChange{{0, fileChange{undoneChat, "ccccc"}}, {5, fileChange{stayChat, "cccccc"}}}, "lclclc"},
		"another chat changes a converted line":  {"lclcl", []lineChange{{0, fileChange{undoneChat, "ccccc"}}, {2, fileChange{stayChat, "ccccc"}}}, "lclcl"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newChangedFile(t, tc.first, eachLineEnding)
			for _, change := range tc.changes {
				f.change(t, change.line, change.fileChange)
			}
			f.wantUndone(t, tc.want)
		})
	}
}

// Taking an undo back writes the undone text anew. Once somebody typed after
// that, the turn's own undo would leave its text standing; that of another turn
// still reaches its own.
func TestSourceRewindAfterARollbackAndLaterTyping(t *testing.T) {
	eachFormat(t, func(t *testing.T, first, second, _ string, write func([]string, string) string) {
		rolledBack := func(t *testing.T, chat string) *changedFile {
			f := newChangedFile(t, first, write)
			f.change(t, 0, fileChange{undoneChat, second})
			f.change(t, 1, fileChange{stayChat, second})
			f.change(t, 2, fileChange{person, second})
			plan, err := f.rewind.Prepare(t.Context(), f.project, chat, f.anchors[chat])
			testutil.FailErr(t, "preview the first undo", err)
			f.apply(t, plan)
			testutil.FailErr(t, "take the undo back", f.rewind.RollbackProject(t.Context(), f.project, plan, func() error { return nil }))
			return f
		}
		t.Run("of the same turn", func(t *testing.T) {
			f := rolledBack(t, undoneChat)
			f.wantUndone(t, first)
			f.change(t, 3, fileChange{person, second})
			f.wantRefused(t, "later_change")
		})
		t.Run("of another turn", func(t *testing.T) {
			f := rolledBack(t, stayChat)
			f.change(t, 3, fileChange{person, second})
			f.wantUndone(t, first)
		})
	})
}

// Without a byte order mark nothing names an earlier UTF-16 encoding, so what an
// undo would give back is not known.
func TestSourceRewindDoesNotGuessAnEncoding(t *testing.T) {
	f := newChangedFile(t, textfile.UTF16LE, inEncoding(t))
	f.change(t, 0, fileChange{undoneChat, textfile.UTF8})
	f.change(t, 1, fileChange{person, textfile.UTF8})
	f.wantRefused(t, "earlier_format_unknown")
}

// Where the ending of a line cannot be told, the undo is refused, while a save
// still writes the text.
func TestSourceRewindDoesNotGuessALineEnding(t *testing.T) {
	block := func(name string) []string {
		lines := make([]string, 150)
		for i := range lines {
			lines[i] = fmt.Sprintf("%s %d", name, i)
		}
		return lines
	}
	repeated := strings.Split(strings.Repeat("same\n", 259)+"same", "\n")
	content := func(top, bottom string) []string {
		return append(append(append([]string{"first"}, block(top)...), repeated...), append(block(bottom), "last")...)
	}
	size := len(content("", ""))
	alternating, turned := strings.Repeat("cl", size/2), "c"+strings.Repeat("cl", size/2)[:size-2]+"l"
	f := newChangedFile(t, "lllll", eachLineEnding)
	f.lines = content("top", "bottom")
	f.agentFixture.write(t, "a.txt", eachLineEnding(f.lines, alternating))
	f.change(t, 0, fileChange{undoneChat, turned})
	f.lines = append(append([]string{f.lines[0]}, content("new top", "new bottom")[1:size-1]...), "last")
	f.change(t, size-1, fileChange{stayChat, turned})
	f.wantRefused(t, "earlier_format_unknown")
}
