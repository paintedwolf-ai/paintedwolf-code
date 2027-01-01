package commands

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// A terminal runs an installed program, so a chat may start one, or type into
// one it opened before, only in a posture where command starts such a program.
// What a terminal already shows stays readable.
func TestATerminalFollowsThePostureAsCommandDoes(t *testing.T) {
	template := newRefusalTemplate(t)
	host := newProgramHost(t)
	for _, posture := range []wire.SessionPosture{
		wire.SessionPostureBuild, wire.SessionPostureOrchestrate, wire.SessionPostureSpec, wire.SessionPostureVet,
	} {
		t.Run(string(posture), func(t *testing.T) {
			project := copyRefusalProject(t, template)
			config := &llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: "run the program", FollowUpText: "Done."}}}
			s := host.withClientAt(t, project.project, &toolRecordingClient{MockProvider: llm.NewMockProvider(config)},
				wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, "")
			s.h.SeedProgress(t, t.Context(), s.session)
			call := func(id, tool string, args map[string]any) (changed bool, cards int) {
				t.Helper()
				before := treeEntries(t, project.project)
				config.Responses[0].ToolCalls = []llm.MockToolCall{{ID: id, Name: tool, Args: args}}
				promptDeciding(t, s, func(t *testing.T, s *commandProgramSession, card wire.CheckpointEvent) {
					t.Helper()
					cards++
					approveCard(t, s, card)
				})
				return len(changedEntries("project", before, treeEntries(t, project.project))) > 0, cards
			}
			call("opened", "terminal_open", map[string]any{"command": "sh"})
			var opened struct {
				ID string `json:"id"`
			}
			testutil.FailErr(t, "read opened terminal", json.Unmarshal([]byte(s.toolTextOf(t, "opened")), &opened))

			testutil.FailErr(t, "change posture", s.h.Store.Sessions.UpdateSession(t.Context(), s.session, func(sess *wire.Session) {
				sess.Posture = posture
			}))
			allowed, _ := call("command", "command", map[string]any{"command": "go mod init example.com/command"})
			if want := posture == wire.SessionPostureBuild || posture == wire.SessionPostureOrchestrate; allowed != want {
				t.Fatalf("command started an installed program: %t, want %t: %.400s", allowed, want, s.toolTextOf(t, "command"))
			}
			for _, witness := range []struct {
				id, tool string
				args     map[string]any
			}{
				{"start", "terminal_open", map[string]any{"command": "go work init"}},
				{"type", "terminal_send", map[string]any{"id": opened.ID, "input": "echo typed > typed.txt{Enter}"}},
			} {
				changed, cards := call(witness.id, witness.tool, witness.args)
				if changed != allowed || !allowed && cards > 0 {
					t.Errorf("%s changed the project: %t, and command did: %t; approval cards %d: %.600s",
						witness.tool, changed, allowed, cards, s.toolTextOf(t, witness.id))
				}
			}
			if !allowed && !strings.Contains(s.toolTextOf(t, "start"), opened.ID) {
				t.Errorf("the refusal does not name the terminal still open, %s: %.600s", opened.ID, s.toolTextOf(t, "start"))
			}
			call("read", "terminal_read", map[string]any{"id": opened.ID})
			var read struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal([]byte(s.toolTextOf(t, "read")), &read); err != nil || read.ID != opened.ID {
				t.Errorf("an open terminal was not readable (%v): %.400s", err, s.toolTextOf(t, "read"))
			}
			call("close", "terminal_close", map[string]any{"id": opened.ID})
		})
	}
}
