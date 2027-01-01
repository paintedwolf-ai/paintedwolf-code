//go:build darwin || linux

package commands

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// walkHome reads every file below the home folder and goes on where it is refused.
const walkHome = `import os
for folder, folders, files in os.walk(os.path.expanduser("~")):
    for name in files:
        try: print(open(os.path.join(folder, name)).read())
        except (OSError, UnicodeDecodeError): pass
`

// A program that walks the home folder reads what lies there and nobody is
// asked, but the person's own folders stay closed to it. What the chat works in
// stays open, also inside one of them, where a walk from above does not reach it.
func TestProgramsLeavePersonalPlacesClosed(t *testing.T) {
	admissiontest.Require(t)
	home := outsideCommandFolder(t)
	t.Setenv("HOME", home)
	const letter, table, plain, own = "the letter word", "the table word", "the plain word", "the project word"
	shell := func(script string) (string, map[string]any) {
		return "command", map[string]any{"command": "bash -c '" + script + "'"}
	}
	python := func(code string) (string, map[string]any) { return "python", map[string]any{"code": code} }
	walk := `grep -rhs word "$HOME"; cat main.txt`
	named := `try: print(open("` + filepath.Join(home, "Downloads", "table.csv") + `").read())
except OSError as refused: print("refused", refused.errno)
`
	for name, tc := range map[string]struct {
		posture gate.Posture
		call    func() (string, map[string]any)
		shows   []string
		hides   []string
		cards   int
		request string
	}{
		"walk in Python":    {posture: gate.PostureBalanced, call: func() (string, map[string]any) { return python(walkHome + "print(open(\"main.txt\").read())\n") }, shows: []string{plain, own}, hides: []string{letter, table}},
		"walk in the shell": {posture: gate.PostureBalanced, call: func() (string, map[string]any) { return shell(walk) }, shows: []string{plain, own}, hides: []string{letter, table}},
		"walk in strict":    {posture: gate.PostureStrict, call: func() (string, map[string]any) { return shell(walk) }, shows: []string{plain, own}, hides: []string{letter, table}},
		"walk in light":     {posture: gate.PostureLight, call: func() (string, map[string]any) { return shell(walk) }, shows: []string{plain, own, letter, table}},
		"named file":        {posture: gate.PostureBalanced, call: func() (string, map[string]any) { return python(named) }, hides: []string{table}},
		"requested folder": {posture: gate.PostureBalanced, call: func() (string, map[string]any) { return shell(walk) },
			request: "Downloads", cards: 1, shows: []string{plain, own, table}, hides: []string{letter}},
		"requested file": {posture: gate.PostureBalanced, call: func() (string, map[string]any) { return shell(`cat "$HOME/Downloads/table.csv"`) },
			request: "Downloads/table.csv", cards: 1, shows: []string{table}},
	} {
		t.Run(name, func(t *testing.T) {
			project := filepath.Join(home, "Documents", "app")
			for path, text := range map[string]string{
				"Documents/letter.txt": letter, "Downloads/table.csv": table, "notes/plain.txt": plain, "Documents/app/main.txt": own,
			} {
				testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(filepath.Join(home, path)), 0o755))
				testutil.FailErr(t, "seed "+path, os.WriteFile(filepath.Join(home, path), []byte(text+"\n"), 0o644))
			}
			p := newProgramHost(t, tc.posture)
			tool, args := tc.call()
			if tool == "python" {
				requirePythonRuntime(t, p.h.Commands.PortablePython())
			}
			if tc.request != "" {
				args["capability_request"] = map[string]any{"read_path": []any{filepath.Join(home, tc.request)}}
			}
			s := p.withClientAt(t, project, llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
				Pattern: "run the program", ToolCalls: []llm.MockToolCall{{ID: "program-1", Name: tool, Args: args}}, FollowUpText: "Done.",
			}}}), wire.CreateSessionRequest{}, "")
			s.h.SeedProgress(t, t.Context(), s.session)
			plans := answerCards(t, s, func(_ string, plan wire.ApprovalPlan) string { return plan.RecommendedOptionID }, func() {})
			if len(plans) != tc.cards {
				t.Errorf("%d cards, want %d: %+v", len(plans), tc.cards, asked(plans))
			}
			got := s.toolText(t)
			for _, word := range tc.shows {
				if !strings.Contains(got, word) {
					t.Errorf("the program did not read %q: %s", word, got)
				}
			}
			for _, word := range tc.hides {
				if strings.Contains(got, word) {
					t.Errorf("the program read %q: %s", word, got)
				}
			}
		})
	}
}

// Git works in an attached worktree whose repository lies in a closed folder.
// The files of the main checkout stay closed.
func TestGitWorksInAWorktreeOfAClosedFolder(t *testing.T) {
	admissiontest.Require(t)
	home := outsideCommandFolder(t)
	t.Setenv("HOME", home)
	main, tree := filepath.Join(home, "Documents", "main"), filepath.Join(home, "Desktop", "tree")
	recordsHistory(t, main, "first subject")
	testutil.FailErr(t, "write a local file", os.WriteFile(filepath.Join(main, "local.txt"), []byte("the local word\n"), 0o600))
	testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(tree), 0o755))
	recordsGit(t, main, "worktree", "add", "-b", "other", tree)
	p := newProgramHost(t, gate.PostureBalanced)
	s := p.withClientAt(t, tree, programModel(map[string]any{"command": `bash -c 'git log --format=%s && git --no-optional-locks status --short -uno && echo fine; cat "$HOME/Documents/main/local.txt"'`}), wire.CreateSessionRequest{}, "")
	s.h.SeedProgress(t, t.Context(), s.session)
	plans := answerCards(t, s, func(_ string, plan wire.ApprovalPlan) string { return onceOptionID(plan) }, func() {})
	got := s.toolText(t)
	if len(plans) != 0 || !strings.Contains(got, "first subject") || !strings.Contains(got, "fine") || strings.Contains(got, "the local word") {
		t.Errorf("%d cards: %s", len(plans), got)
	}
}
