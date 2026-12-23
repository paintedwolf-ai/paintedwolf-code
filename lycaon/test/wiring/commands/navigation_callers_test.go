package commands

import (
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	wire "github.com/lycaon/lycaon/pkg/api"
)

var (
	reachPointer = regexp.MustCompile(`@output/reach/[^\s)]+\.txt`)
	callersLine  = regexp.MustCompile(`(?m)^callers: (.+)$`)
)

// runNext has the session's model run one command and returns its outcome with
// everything the model received for it.
func (p *programHost) runNext(t *testing.T, s *commandProgramSession, program string) (command.ProgramOutcome, string) {
	t.Helper()
	call := uuid.NewString()
	p.models.use(s.session, llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
		Pattern:      "run the program",
		ToolCalls:    []llm.MockToolCall{{ID: call, Name: "command", Args: map[string]any{"command": program}}},
		FollowUpText: "Program finished.",
	}}}))
	testutil.FailErr(t, "prompt", s.prompt(t.Context()))
	msgs, err := s.h.Store.Transcript.GetMessages(t.Context(), s.session)
	testutil.FailErr(t, "read transcript", err)
	for _, msg := range msgs {
		if msg.Role == wire.MessageRoleTool && msg.ToolResult != nil && msg.ToolResult.ToolCallID == call {
			return s.outcome(t, call), msg.ToolResult.Content
		}
	}
	t.Fatalf("no result for %q", program)
	return command.ProgramOutcome{}, ""
}

// callers makes a change, then reads the finished list behind its note the way
// the session's model would and returns the commands that the list names.
func (p *programHost) callers(t *testing.T, s *commandProgramSession, change string) []string {
	t.Helper()
	_, received := p.runNext(t, s, change)
	pointer := reachPointer.FindString(received)
	if pointer == "" {
		t.Fatalf("change %q came back without a list: %s", change, received)
	}
	var list string
	testutil.WaitFor(t, "the finished list "+pointer, func() bool {
		read, _ := p.runNext(t, s, "cat "+pointer)
		list = read.Stdout
		return strings.HasPrefix(list, "state: complete\n")
	})
	var out []string
	for _, line := range callersLine.FindAllStringSubmatch(list, -1) {
		out = append(out, line[1])
	}
	return out
}

func writeProgram(rel, content string) string {
	format := strings.NewReplacer(`\`, `\\`, "%", "%%", "\n", `\n`).Replace(content)
	return "printf '" + format + "' > " + rel
}

// Two functions share a name. The list behind the note about the changed one
// names a command, and running that command as written gives the calls of the
// changed function and none of the other's.
func TestNavigationListSeparatesCallersOfOneName(t *testing.T) {
	p := newProgramHost(t)
	dir := t.TempDir()
	type fixture struct{ lang, rel, after string }
	var fixtures []fixture
	for _, lang := range filekind.SupportedLanguages() {
		if !filekind.IsCallableLanguage(lang) || !graph.ListsCalls(lang) {
			continue
		}
		sample, ok := grammar.Editable[lang]
		if !ok {
			t.Errorf("no sample for %s", lang)
			continue
		}
		at := strings.Index(sample.Text, "old")
		before := sample.Text[:at] + strings.Replace(sample.Text[at:], "1", "9", 1)
		changed := path.Join(lang, "changed", sample.Path)
		for rel, text := range map[string]string{changed: before, path.Join(lang, "other", sample.Path): sample.Text} {
			full := filepath.Join(dir, filepath.FromSlash(rel))
			testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(full), 0o755))
			testutil.FailErr(t, "write sample", os.WriteFile(full, []byte(text), 0o644))
		}
		fixtures = append(fixtures, fixture{lang, changed, sample.Text})
	}
	s := p.withClientAt(t, dir, nil, wire.CreateSessionRequest{}, "")
	s.h.SeedProgress(t, t.Context(), s.session)
	for _, f := range fixtures {
		t.Run(f.lang, func(t *testing.T) {
			commands := p.callers(t, s, writeProgram(f.rel, f.after))
			if len(commands) != 1 {
				t.Fatalf("list names %d commands, want 1: %q", len(commands), commands)
			}
			answer, _ := p.runNext(t, s, commands[0])
			rows := strings.Split(strings.TrimSuffix(answer.Stdout, "\n"), "\n")
			if len(rows) != 1 || !strings.HasPrefix(rows[0], f.rel+"|") {
				t.Fatalf("%s\ngave %q (status %d, %s), want the one call in %s", commands[0], answer.Stdout, answer.Status, answer.Stderr, f.rel)
			}
		})
	}
}

// A moved or renamed function is named where it is now.
func TestNavigationListFollowsAMovedFunction(t *testing.T) {
	p := newProgramHost(t)
	dir := t.TempDir()
	for rel, text := range map[string]string{
		"a/a.go":       "package a\n\nfunc Old() int { return 1 }\n\nfunc Use() int { return Fresh() }\n",
		"other/one.go": "package other\n\nfunc Fresh() int { return 1 }\n\nfunc Use() int { return Fresh() }\n",
	} {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(full), 0o755))
		testutil.FailErr(t, "write source", os.WriteFile(full, []byte(text), 0o644))
	}
	s := p.withClientAt(t, dir, nil, wire.CreateSessionRequest{}, "")
	s.h.SeedProgress(t, t.Context(), s.session)
	const moved = "package a\n\nfunc Use() int { return Fresh() }\n\n// Fresh was Old.\nfunc Fresh() int { return 1 }\n"
	commands := p.callers(t, s, writeProgram("a/a.go", moved))
	if len(commands) != 1 {
		t.Fatalf("commands = %q, want one for the renamed function", commands)
	}
	if answer, _ := p.runNext(t, s, commands[0]); !strings.HasPrefix(answer.Stdout, "a/a.go|3|") || strings.Count(answer.Stdout, "\n") != 1 {
		t.Fatalf("%s\ngave %q (%s)", commands[0], answer.Stdout, answer.Stderr)
	}
}
