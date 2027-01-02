package commands

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// The host offers a read of an app file exactly where a person can release it,
// and every other command on that file stays refused without a question.
func TestAppFileOpensOnlyToTheReadTheHostOffers(t *testing.T) {
	host := newProgramHost(t)
	state, err := configdir.UserConfigDir()
	testutil.FailErr(t, "find the state folder", err)
	folder := filepath.Join(state, "offered")
	testutil.FailErr(t, "create app folder", os.MkdirAll(filepath.Join(folder, "sub"), 0o700))
	for name, offered := range map[string]bool{"notes.txt": true, ".env": false, "sub": false, "missing.txt": false} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(folder, name)
			if name != "sub" && name != "missing.txt" {
				testutil.FailErr(t, "seed app file", os.WriteFile(path, []byte("kept text\n"), 0o600))
			}
			config := &llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: "run the program", FollowUpText: "Done."}}}
			s := host.withClientAt(t, newSeededGitWorkDir(t), llm.NewMockProvider(config), wire.CreateSessionRequest{}, "")
			s.h.SeedProgress(t, t.Context(), s.session)
			run := func(id, program string) (read, asked bool) {
				before := approvalCards(t, s)
				config.Responses[0].ToolCalls = []llm.MockToolCall{{ID: id, Name: "command", Args: map[string]any{"command": program}}}
				promptDeciding(t, s, approveCard)
				out := s.outcome(t, id)
				t.Logf("%s: %+v", program, out)
				return out.Refusal == nil && out.Status == 0, approvalCards(t, s) != before
			}
			if read, asked := run("count", `wc -l '`+path+`'`); read || asked {
				t.Errorf("wc: read %t, asked %t", read, asked)
			}
			if got := confine.ExactReadAsks(path, "", ""); got != offered {
				t.Errorf("offered %t, want %t", got, offered)
			}
			if read, asked := run("cat", `cat '`+path+`'`); read != offered || asked != offered {
				t.Errorf("cat: read %t, asked %t, offered %t", read, asked, offered)
			}
			if !offered {
				if read, asked := run("head", `head -n 1 '`+path+`'`); read || asked {
					t.Errorf("head: read %t, asked %t", read, asked)
				}
			}
		})
	}
	t.Run("mixed operands refuse before asking", func(t *testing.T) {
		notes := filepath.Join(folder, "notes.txt")
		env := filepath.Join(folder, ".env")
		testutil.FailErr(t, "seed notes", os.WriteFile(notes, []byte("kept text\n"), 0o600))
		testutil.FailErr(t, "seed env", os.WriteFile(env, []byte("SECRET=1\n"), 0o600))
		config := &llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: "run the program", FollowUpText: "Done."}}}
		s := host.withClientAt(t, newSeededGitWorkDir(t), llm.NewMockProvider(config), wire.CreateSessionRequest{}, "")
		s.h.SeedProgress(t, t.Context(), s.session)
		before := approvalCards(t, s)
		config.Responses[0].ToolCalls = []llm.MockToolCall{{ID: "mixed", Name: "command", Args: map[string]any{"command": `cat '` + notes + `' '` + env + `'`}}}
		promptDeciding(t, s, approveCard)
		out := s.outcome(t, "mixed")
		if out.Refusal == nil || approvalCards(t, s) != before {
			t.Errorf("mixed cat: refusal=%+v cards=%d", out.Refusal, approvalCards(t, s)-before)
		}
	})
}
