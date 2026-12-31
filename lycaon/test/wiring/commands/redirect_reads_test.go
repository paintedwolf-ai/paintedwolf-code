//go:build darwin || linux

package commands

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/tools"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// readingCommands name their file last and read the same content from a redirect.
var readingCommands = []string{
	"tail -n 1", "cat", "head -n 1", "nl", "wc -l", "sort", "uniq", "cut -c 1", "tac", "rev", "od -c", "base64",
	"grep -c alpha", "sed -n 1p", "awk 1", "sha256sum", "md5sum",
}

// readingPlaces calls check for an ordinary and a sensitive file, in the project
// and outside. seed puts the files there once the project exists.
func readingPlaces(t *testing.T, check func(t *testing.T, place, folder, file string, seed func(project string))) {
	t.Helper()
	for _, name := range []string{"project", "outside"} {
		for _, file := range []string{"b.txt", ".env"} {
			t.Run(name+"/"+file, func(t *testing.T) {
				folder, seed := "sub", func(project string) { seedSensitive(t, project) }
				if name == "outside" {
					folder, file, seed = outsideCommandFolder(t), map[string]string{"b.txt": "a.txt", ".env": ".env"}[file], func(string) {}
					seedSensitive(t, folder)
				}
				check(t, name, folder, file, seed)
			})
		}
	}
}

// programSequence is a model that runs one program after another in one turn.
type programSequence struct {
	*llm.MockProvider
	mu       sync.Mutex
	programs []wire.ToolCall
}

func (m *programSequence) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	if !slices.ContainsFunc(req.Tools, func(tool tools.ToolMeta) bool { return tool.Name == "command" }) {
		return m.MockProvider.Complete(ctx, req)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.programs) == 0 {
		return &modelcall.Completion{Content: "Done."}, nil
	}
	next := m.programs[0]
	m.programs = m.programs[1:]
	return &modelcall.Completion{ToolCalls: []wire.ToolCall{next}}, nil
}

func (m *programSequence) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	completion, err := m.Complete(ctx, req)
	if err != nil {
		return nil, err
	}
	chunks := make(chan modelcall.StreamChunk, 1)
	chunks <- modelcall.StreamChunk{Content: completion.Content, ToolCalls: completion.ToolCalls, Done: true}
	close(chunks)
	return chunks, nil
}

// cardsPerProgram runs each command as a program of its own in one chat and
// returns the approvals of each. A program that starts with ls gets the lasting
// answer, every other one is allowed once.
func cardsPerProgram(t *testing.T, p *programHost, commands []string, rule string, seed func(project string)) [][]wire.ApprovalPlan {
	t.Helper()
	model := &programSequence{MockProvider: llm.NewMockProvider(&llm.MockConfig{})}
	calls := map[string]int{}
	for i, command := range commands {
		id := fmt.Sprintf("program-%d", i+1)
		calls[id] = i
		model.programs = append(model.programs, wire.ToolCall{ID: id, Name: "command", Args: map[string]any{"command": command}})
	}
	s := p.withClientAt(t, t.TempDir(), model, wire.CreateSessionRequest{}, rule)
	s.h.SeedProgress(t, t.Context(), s.session)
	seed(s.dir)
	cards := make([][]wire.ApprovalPlan, len(commands))
	answerCards(t, s, func(call string, plan wire.ApprovalPlan) string {
		i, ok := calls[call]
		if !ok {
			t.Errorf("an approval belongs to no program: %q", call)
			return ""
		}
		cards[i] = append(cards[i], plan)
		if strings.HasPrefix(commands[i], "ls ") {
			return plan.RecommendedOptionID
		}
		return onceOptionID(plan)
	}, func() {})
	for call, i := range calls {
		if outcome := s.outcome(t, call); outcome.State != "completed" || outcome.Status != 0 || outcome.Refusal != nil {
			t.Errorf("%s did not run after its answers: %+v %+v", commands[i], outcome, outcome.Refusal)
		}
	}
	return cards
}

// A file behind "<" is read by the command it stands at, so it asks what the
// same file asks as an argument, whatever was answered before.
func TestARedirectAsksWhatTheCommandAsksForTheFile(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	same := func(t *testing.T, commands []string, cards [][]wire.ApprovalPlan, named int) {
		t.Helper()
		if len(cards[named]) != len(cards[named+1]) {
			t.Errorf("%q and %q ask differently:\n%v\n%v", commands[named], commands[named+1], asked(cards[named]), asked(cards[named+1]))
		}
	}
	for name, rule := range map[string]string{
		"no rule": "", "a rule on command": "  - category: tool\n    pattern: command\n    effect: ask\n",
		"a rule on read": tailToolRule, "a rule on tail": tailCommandRule,
	} {
		t.Run(name, func(t *testing.T) {
			readingPlaces(t, func(t *testing.T, place, folder, file string, seed func(string)) {
				path := filepath.Join(folder, file)
				named, redirected := "tail -n 1 "+path, "tail -n 1 < "+path
				commands := []string{
					named, redirected, "head -n 1 " + path + "; " + named, "head -n 1 " + path + "; " + redirected,
					"ls " + folder, named, redirected,
				}
				cards := cardsPerProgram(t, p, commands, rule, seed)
				for _, i := range []int{0, 2, 5} {
					same(t, commands, cards, i)
				}
				if rule == "" {
					for i, want := range map[int]bool{0: place == "outside" || file == ".env", 5: file == ".env"} {
						if got := len(cards[i]) == 1; got != want {
							t.Errorf("%q asked: %v", commands[i], asked(cards[i]))
						}
					}
				}
			})
		})
	}
	t.Run("every reading command", func(t *testing.T) {
		readingPlaces(t, func(t *testing.T, _, folder, file string, seed func(string)) {
			path := filepath.Join(folder, file)
			var commands []string
			for _, command := range readingCommands {
				commands = append(commands, command+" "+path, command+" < "+path)
			}
			cards := cardsPerProgram(t, p, commands, "", seed)
			for i := 0; i < len(commands); i += 2 {
				same(t, commands, cards, i)
			}
		})
	})
}

// A rule on the tool is answered once for the program, wherever a redirect stands.
func TestARuleOnAToolIsAnsweredOnceForItsRedirects(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	for _, tool := range []string{"command", "read"} {
		for _, command := range []string{
			"tail -n 1 < sub/b.txt",
			"for i in 1 2 3; do tail -n 1 < sub/b.txt; done",
			"tail -n 1 sub/b.txt; { cat; } < sub/b.txt",
			"tail -n 1 sub/b.txt; while read -r line; do echo x; done < sub/b.txt",
		} {
			t.Run(tool+"/"+command, func(t *testing.T) {
				s := programCallsUnder(t, p, strings.NewReplacer(), []string{command}, "  - category: tool\n    pattern: "+tool+"\n    effect: ask\n")
				seedSensitive(t, s.dir)
				if plans := allowEveryCard(t, s); len(plans) != 1 {
					t.Errorf("%d approvals, want 1: %v", len(plans), asked(plans))
				}
			})
		}
	}
}

// A statement that may send asks when its input redirect names a file the first
// card did not show, and does not ask again when the first card already showed
// that file.
func TestMaySendRedirectAsksOnlyWhenUnshownOnFirstCard(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	const rule = "  - category: tool\n    pattern: command\n    effect: ask\n"
	t.Run("shown on first card", func(t *testing.T) {
		s := programCallsUnder(t, p, strings.NewReplacer(), []string{"{ cat; } < sub/b.txt"}, rule)
		seedSensitive(t, s.dir)
		if plans := allowEveryCard(t, s); len(plans) != 1 {
			t.Errorf("%d approvals, want 1: %v", len(plans), asked(plans))
		}
	})
	t.Run("unshown on first card", func(t *testing.T) {
		s := programCallsUnder(t, p, strings.NewReplacer(), []string{"f=sub/b.txt; { cat; } < \"$f\""}, rule)
		seedSensitive(t, s.dir)
		if plans := allowEveryCard(t, s); len(plans) != 2 {
			t.Errorf("%d approvals, want 2: %v", len(plans), asked(plans))
		}
	})
}

// What a card showed a command doing to a file opens nothing else about it to
// another command. The rule makes the first one ask in every case.
func TestAnAnswerGivesAnotherCommandOnlyWhatItsCardNamed(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	actions := map[string]string{
		"read": "cat FILE", "names": "stat FILE", "mode": "chmod 600 FILE", "write": "sed -i s/alpha/beta/ FILE",
	}
	for _, file := range []string{".env", "a.txt"} {
		for name, first := range actions {
			t.Run(file+"/"+name, func(t *testing.T) {
				folder := outsideCommandFolder(t)
				seedSensitive(t, folder)
				commands := []string{first}
				for other, second := range actions {
					if other != name {
						commands = append(commands, second, first+"; "+second)
					}
				}
				for i := range commands {
					commands[i] = strings.ReplaceAll(commands[i], "FILE", filepath.Join(folder, file))
				}
				word, _, _ := strings.Cut(first, " ")
				cards := cardsPerProgram(t, p, commands, "  - category: command\n    pattern: \""+word+" *\"\n    effect: ask\n", func(string) {})
				for i := 1; i < len(commands); i += 2 {
					if got, want := len(cards[i+1]), len(cards[0])+len(cards[i]); got != want {
						t.Errorf("%q asked %d times, want %d: %v", commands[i+1], got, want, asked(cards[i+1]))
					}
				}
			})
		}
	}
}
