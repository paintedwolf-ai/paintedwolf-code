package commands

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// A terminal runs an installed program, so a chat may start one, or type into
// one it opened before, only in a posture where command starts such a program.
// What a terminal already shows stays readable. Terminals run in the sandbox
// here, so a write in the project is one that the sandbox permits.
func TestATerminalFollowsThePostureAsCommandDoes(t *testing.T) {
	testutil.RequireConfinement(t, confine.Available())
	template := newRefusalTemplate(t)
	host := newProgramHost(t)
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "on")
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
			terminalID := func(call string) string {
				t.Helper()
				var out struct {
					ID       string `json:"id"`
					Confined *bool  `json:"confined"`
				}
				text := s.toolTextOf(t, call)
				_, body, _, ok := hostmarker.SplitToolJSONBody(text)
				if !ok || json.Unmarshal([]byte(body), &out) != nil || out.ID == "" {
					t.Fatalf("%s returned no terminal: %.600s", call, text)
				}
				if call == "opened" && out.Confined == nil || out.Confined != nil && !*out.Confined {
					t.Fatalf("%s names a terminal outside the sandbox: %.600s", call, text)
				}
				return out.ID
			}
			opened := terminalID("opened")
			escaped := filepath.Join(filepath.Dir(project.project), "escaped.txt")
			call("escape", "terminal_send", map[string]any{"id": opened, "input": "echo escaped > '" + escaped + "'{Enter}"})
			if _, err := os.Stat(escaped); !os.IsNotExist(err) {
				t.Fatalf("a terminal wrote outside the write roots, %v: %.600s", err, s.toolTextOf(t, "escape"))
			}
			t.Logf("in the sandbox, outside the write roots: %.1200s", s.toolTextOf(t, "escape"))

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
				{"type", "terminal_send", map[string]any{"id": opened, "input": "echo typed > typed.txt{Enter}"}},
			} {
				changed, cards := call(witness.id, witness.tool, witness.args)
				if changed != allowed || !allowed && cards > 0 {
					t.Errorf("%s changed the project: %t, and command did: %t; approval cards %d: %.600s",
						witness.tool, changed, allowed, cards, s.toolTextOf(t, witness.id))
				}
			}
			if !allowed && !strings.Contains(s.toolTextOf(t, "start"), opened) {
				t.Errorf("the refusal does not name the terminal still open, %s: %.600s", opened, s.toolTextOf(t, "start"))
			}
			call("read", "terminal_read", map[string]any{"id": opened})
			if read := terminalID("read"); read != opened {
				t.Errorf("reading terminal %s returned %s", opened, read)
			}
			call("close", "terminal_close", map[string]any{"id": opened})
			if closed := terminalID("close"); closed != opened {
				t.Errorf("closing terminal %s returned %s", opened, closed)
			}
		})
	}
}
