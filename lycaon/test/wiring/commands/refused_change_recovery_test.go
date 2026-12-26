package commands

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// A refused change stays in the request until a call is recorded as changing
// that file, however either call spelled the path.
func TestRefusedChangeEndsWithTheRecordedChange(t *testing.T) {
	for _, tc := range []struct {
		name, command string
		listed        bool
	}{
		{"the same file", "printf 'new\\n' > a.txt", false},
		{"the same file through its folder", "cd sub && printf 'new\\n' > ../a.txt", false},
		{"the same file moved away", "mv a.txt sub/moved.txt", false},
		{"another file", "printf 'new\\n' > sub/b.txt", true},
		{"no change", "cat a.txt", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var before, after bool
			lists := func(req modelcall.CompletionRequest) bool {
				for _, message := range req.Messages {
					if message.Role != wire.MessageRoleTool && strings.Contains(message.Content, "call-b") {
						return true
					}
				}
				return false
			}
			script := &wiring.CitableScriptLLM{Steps: []wiring.CitableStep{
				{Tool: toolcontract.ToolRestoreVersion, Args: map[string]any{"path": "./a.txt"}},
				{Text: func(req modelcall.CompletionRequest) string { before = lists(req); return "" }, Command: tc.command},
				{Text: func(req modelcall.CompletionRequest) string { after = lists(req); return "Done." }},
			}}
			h := wiring.BuildForTest(t, wiring.WithLLMClient(script))
			dir := t.TempDir()
			wiring.WriteTestProjectApprovalsAllowWrite(t, dir)
			testutil.FailErr(t, "create folder", os.Mkdir(filepath.Join(dir, "sub"), 0o755))
			testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("old\n"), 0o644))
			sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, dir)
			testutil.FailErr(t, "create session", err)
			wiring.AttachDefaultAmbient(t, h, t.Context(), sess.ID)
			h.SeedProgress(t, t.Context(), sess.ID)
			_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "change it")
			testutil.FailErr(t, "prompt", err)
			if !before {
				t.Fatal("the refused change was not listed after it was refused")
			}
			if after != tc.listed {
				t.Fatalf("after the command the refused change is listed = %v, want %v", after, tc.listed)
			}
		})
	}
}
