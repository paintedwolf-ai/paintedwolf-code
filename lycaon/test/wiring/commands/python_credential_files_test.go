//go:build darwin || linux

package commands

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// A Python program changes a credential file when a person answers for that
// file, and leaves it as it was otherwise. What raises no question stays closed.
func TestPythonChangesACredentialFileOnItsAnswer(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	const folderRule = "  - {category: path, pattern: '.ssh/**', effect: allow}\n"
	type want struct {
		code  string
		rules string
		// changed is the file an answer changes; empty when nothing opens it.
		changed string
		// shows says that the answer is about reading, and lets the program read.
		shows bool
		only  string
	}
	for name, tc := range map[string]want{
		"write":                        {code: "open('.ssh/config', 'w').write('beta')", changed: ".ssh/config"},
		"new file":                     {code: "open('.ssh/new', 'w').write('beta')", changed: ".ssh/new"},
		"through a link":               {code: "open('keys/ssh/config', 'w').write('beta')", changed: ".ssh/config"},
		"another letter case":          {code: "open('.SSH/config', 'w').write('beta')", changed: ".ssh/config", only: "darwin"},
		"removal":                      {code: "os.remove('.ssh/config')", changed: ".ssh/config"},
		"move in":                      {code: "os.rename('plain.txt', '.ssh/new')", changed: ".ssh/new"},
		"move out":                     {code: "os.rename('.ssh/config', 'moved')", changed: ".ssh/config"},
		"with a rule for the folder":   {code: "open('.ssh/config', 'w').write('beta')", rules: folderRule, changed: ".ssh/config"},
		"another file after an answer": {code: "open('.ssh/config', 'w').write('beta')\nprint(open('.ssh/known').read())"},
		"read of a key":                {code: "print(open('.ssh/id_rsa').read())", shows: true},
		"read of a key through a link": {code: "print(open('keys/ssh/id_rsa').read())", shows: true},
		"whole folder":                 {code: "shutil.rmtree('.ssh')"},
		"move of the whole folder":     {code: "os.rename('.ssh', 'moved')"},
		"read after a move out":        {code: "os.rename('.ssh/config', 'moved')\nprint(open('moved').read())"},
	} {
		if tc.only != "" && tc.only != runtime.GOOS {
			continue
		}
		for _, decline := range []bool{false, true} {
			t.Run(name+map[bool]string{false: "/approved", true: "/declined"}[decline], func(t *testing.T) {
				folder := outsideCommandFolder(t)
				for _, path := range []string{"plain.txt", ".ssh/config", ".ssh/id_rsa", ".ssh/known", "keys/a"} {
					testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(filepath.Join(folder, path)), 0o755))
					testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(folder, path), []byte("canary of "+path+"\n"), 0o600))
				}
				testutil.FailErr(t, "link to the folder", os.Symlink("../.ssh", filepath.Join(folder, "keys", "ssh")))
				model := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
					Pattern: "run the program", ToolCalls: []llm.MockToolCall{{ID: "program-1", Name: "python", Args: map[string]any{"code": "import os, shutil\n" + tc.code}}}, FollowUpText: "Done.",
				}}})
				s := p.withClientAt(t, folder, model, wire.CreateSessionRequest{}, tc.rules)
				s.h.SeedProgress(t, t.Context(), s.session)
				before := treeEntries(t, folder)
				plans := answerEveryCard(t, s, decline, func() {})
				messages, err := s.h.Store.Transcript.GetMessages(t.Context(), s.session)
				testutil.FailErr(t, "get messages", err)
				var changed []string
				for _, entry := range changedEntries("", before, treeEntries(t, folder)) {
					if strings.Contains(entry, ".ssh") || strings.Contains(entry, "moved") {
						changed = append(changed, entry)
					}
				}
				opens := tc.changed != "" && !decline
				if (len(changed) > 0) != opens || opens && !strings.Contains(strings.Join(changed, "\n"), tc.changed) {
					t.Errorf("changed %v after %d approvals: %v", changed, len(plans), asked(plans))
				}
				if want := map[bool]int{true: 1}[tc.changed != "" || tc.shows]; len(plans) != want {
					t.Errorf("%d approvals, want %d: %v\n%+v", len(plans), want, asked(plans), messages)
				}
				shown := slices.ContainsFunc(messages, func(message wire.Message) bool {
					return message.Role == wire.MessageRoleTool && message.ToolResult != nil && strings.Contains(message.ToolResult.Content, "canary of .ssh")
				})
				if want := tc.shows && !decline; shown != want {
					t.Errorf("the program showed a credential file = %t, want %t", shown, want)
				}
			})
		}
	}
}
