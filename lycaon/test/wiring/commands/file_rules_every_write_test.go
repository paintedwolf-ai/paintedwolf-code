package commands

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// classifiedFiles are one file for each shipped file rule, relative to the
// home folder.
var classifiedFiles = map[string]string{
	"native-git-config":         ".gitconfig",
	"native-git-hook-install":   "repos/mirror.git/hooks/post-receive",
	"native-path-binary-shadow": "bin/git",
	"native-security-config":    ".ssh/config",
	"native-service-definition": ".config/systemd/user/fixture.service",
	"native-shell-startup-file": ".zshrc",
	"native-ssh-access-file":    ".ssh/authorized_keys",
}

// fileActions are ways to touch one file through the tools a model has.
var fileActions = map[string]struct {
	tool   string
	call   string
	writes bool
}{
	"sed":          {"command", "sed -i 's/alpha/beta/' '%s'", true},
	"copy":         {"command", "cp notes.txt '%s'", true},
	"redirect":     {"command", "echo beta > '%s'", true},
	"remove":       {"command", "rm '%s'", true},
	"python":       {"python", "open(%q, 'w').write('beta\\n')", true},
	"read":         {"command", "cat '%s'", false},
	"python reads": {"python", "print(open(%q).read())", false},
	"copy from":    {"command", "cp '%s' copied.txt", false},
}

// answeredCards runs the session's prompt, allows every approval it asks for
// once, and returns them.
func answeredCards(t *testing.T, s *commandProgramSession) []wire.ToolApprovalPayload {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- s.prompt(t.Context()) }()
	kind := wire.CheckpointKindToolApproval
	var cards []wire.ToolApprovalPayload
	testutil.WaitFor(t, "the action ends, answering its approvals", func() bool {
		select {
		case err := <-done:
			testutil.FailErr(t, "run the action", err)
			return true
		default:
		}
		pending, err := s.h.Sessions.Checkpoints.ListPending(t.Context(), s.session, &kind)
		if err != nil {
			return false
		}
		for _, checkpoint := range pending {
			plan := checkpoint.ToolApproval.Plan
			cards = append(cards, *checkpoint.ToolApproval)
			_, err := s.h.Sessions.Checkpoints.(*hitl.Checkpoints).Authority.ResolveApprovalOptionBy(s.h.OwnerCtx(t, t.Context()), s.session, checkpoint.ID,
				onceOptionID(plan), hitl.HumanApproval().WithPathRungs(chosenPathRungs(plan, false)))
			testutil.FailErr(t, "answer approval", err)
		}
		return false
	})
	return cards
}

// TestProofFileRules is unfinished: it records which approvals each action asks
// for and does not yet assert them.
func TestProofFileRules(t *testing.T) {
	for _, place := range []string{"outside the project", "inside the project"} {
		t.Run(place, func(t *testing.T) {
			home := outsideCommandFolder(t)
			t.Setenv("HOME", home)
			p := newProgramHost(t, gate.PostureBalanced)
			for rule, rel := range classifiedFiles {
				for name, action := range fileActions {
					t.Run(rule+"/"+name, func(t *testing.T) {
						dir := filepath.Join(home, strings.ReplaceAll(rule+"-"+name, " ", "-"))
						if place == "outside the project" {
							dir = t.TempDir()
						}
						file := filepath.Join(home, rel)
						if place != "outside the project" {
							if rule != "native-git-hook-install" {
								t.Skip("proof")
							}
							file = filepath.Join(dir, rel)
						}
						testutil.FailErr(t, "create project", os.MkdirAll(dir, 0o755))
						testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(file), 0o755))
						testutil.FailErr(t, "seed file", os.WriteFile(file, []byte("alpha\n"), 0o644))
						testutil.FailErr(t, "seed notes", os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("beta\n"), 0o644))
						key := "command"
						if action.tool == "python" {
							key = "code"
						}
						args := map[string]any{key: fmt.Sprintf(action.call, file)}
						if action.tool == "python" {
							args["capability_request"] = map[string]any{"write_root": filepath.Dir(file) + "/"}
						}
						var model modelcall.LLMClient = llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
							Pattern: "run the program", ToolCalls: []llm.MockToolCall{{ID: "program-1", Name: action.tool, Args: args}}, FollowUpText: "Done.",
						}}})
						s := p.withClientAt(t, dir, model, wire.CreateSessionRequest{}, "")
						s.h.SeedProgress(t, t.Context(), s.session)
						cards := answeredCards(t, s)
						var seen []string
						for _, card := range cards {
							seen = append(seen, fmt.Sprint(card.Plan.Reasons), fmt.Sprintf("%+v", card.Plan.Presentation.Detection))
						}
						after, _ := os.ReadFile(file)
						raised := slices.ContainsFunc(cards, func(c wire.ToolApprovalPayload) bool { return c.Plan.Presentation.Detection != nil })
						t.Logf("PROOF|%s|%s|%s|raised=%v|cards=%d|%v|after=%q", place, rule, name, raised, len(cards), seen, after)
						if string(after) == "alpha\n" && action.writes {
							t.Logf("PROOFDETAIL|%s|%s|%.900s", rule, name, s.result(t))
						}
					})
				}
			}
		})
	}
}
