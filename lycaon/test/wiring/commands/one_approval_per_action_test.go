package commands

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// allowEveryCard runs the session's prompt, allows each approval it asks for
// once, and returns those approvals in order.
func allowEveryCard(t *testing.T, s *commandProgramSession) []wire.ApprovalPlan {
	t.Helper()
	return answerEveryCard(t, s, false, func() {})
}

// answerEveryCard allows or declines each approval. whileOpen runs once,
// between the first approval appearing and its answer.
func answerEveryCard(t *testing.T, s *commandProgramSession, decline bool, whileOpen func()) []wire.ApprovalPlan {
	t.Helper()
	return answerCards(t, s, func(_ string, plan wire.ApprovalPlan) string {
		if decline {
			return ""
		}
		return onceOptionID(plan)
	}, whileOpen)
}

// answerCards gives the approval of each tool call the option that choose names;
// none declines.
func answerCards(t *testing.T, s *commandProgramSession, choose func(call string, plan wire.ApprovalPlan) string, whileOpen func()) []wire.ApprovalPlan {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- s.prompt(t.Context()) }()
	kind := wire.CheckpointKindToolApproval
	var plans []wire.ApprovalPlan
	testutil.WaitFor(t, "the action ends, allowing its approvals", func() bool {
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
			if plans = append(plans, plan); len(plans) == 1 {
				whileOpen()
			}
			option := choose(checkpoint.ToolApproval.ToolCallID, plan)
			if option == "" {
				_, err := s.h.Sessions.Checkpoints.ResolveCheckpoint(s.h.OwnerCtx(t, t.Context()), s.session, checkpoint.ID, kind, &hitl.DecisionResult{Approved: false}, nil)
				testutil.FailErr(t, "decline approval", err)
				continue
			}
			_, err := s.h.Sessions.Checkpoints.(*hitl.Checkpoints).Authority.ResolveApprovalOptionBy(s.h.OwnerCtx(t, t.Context()), s.session, checkpoint.ID,
				option, hitl.HumanApproval().WithPathRungs(chosenPathRungs(plan, false)))
			testutil.FailErr(t, "answer approval", err)
		}
		return false
	})
	return plans
}

const gone = "gone"

// requireFileState checks what an action left: a file's content, its "mode 600",
// its "year 2020", or that it is gone.
func requireFileState(t *testing.T, path, want string) {
	t.Helper()
	info, err := os.Lstat(path)
	if want == gone {
		if !os.IsNotExist(err) {
			t.Errorf("%s is still there: %v", path, err)
		}
		return
	}
	if err != nil {
		t.Errorf("read what the action left: %v", err)
		return
	}
	var got string
	switch {
	case strings.HasPrefix(want, "mode "):
		got = fmt.Sprintf("mode %o", info.Mode().Perm())
	case strings.HasPrefix(want, "year "):
		got = fmt.Sprintf("year %d", info.ModTime().UTC().Year())
	default:
		body, err := os.ReadFile(path)
		testutil.FailErr(t, "read what the action left", err)
		got = string(body)
	}
	if got != want {
		t.Errorf("the action left %s as %q, want %q", path, got, want)
	}
}

// A person answers one action once: the approval of a command holds for the
// files it named, also when a script names one of them.
func TestOneActionAsksOnce(t *testing.T) {
	home := outsideCommandFolder(t)
	t.Setenv("HOME", home)
	project := outsideCommandFolder(t)
	p := newProgramHost(t, gate.PostureBalanced)
	const protected, second = ".ssh/config", ".ssh/authorized_keys"
	for name, action := range map[string]struct {
		command string
		after   map[string]string
	}{
		"edit in place":              {command: "sed -i 's/alpha/beta/' ~/.ssh/config", after: map[string]string{protected: "beta\n"}},
		"copy onto":                  {command: "cp notes.txt ~/.ssh/config", after: map[string]string{protected: "beta\n"}},
		"redirect":                   {command: "echo beta > ~/.ssh/config", after: map[string]string{protected: "beta\n"}},
		"remove":                     {command: "rm ~/.ssh/config", after: map[string]string{protected: gone}},
		"compress":                   {command: "gzip ~/.ssh/config", after: map[string]string{protected: gone}},
		"move away":                  {command: "mv ~/.ssh/config moved.txt", after: map[string]string{protected: gone, "moved.txt": "alpha\n"}},
		"change mode":                {command: "chmod 700 ~/.ssh/config", after: map[string]string{protected: "mode 700"}},
		"script from a file":         {command: "sed -i -f edit.sed ~/.ssh/config", after: map[string]string{protected: "beta\n"}},
		"two files":                  {command: "sed -i 's/alpha/beta/' ~/.ssh/config ~/.ssh/authorized_keys", after: map[string]string{protected: "beta\n", second: "beta\nold\n"}},
		"script names a second file": {command: "sed -n -f second.sed ~/.ssh/config", after: map[string]string{second: "alpha\n"}},
	} {
		for place, folder := range map[string]string{"inside the folder": home, "outside the folder": project} {
			t.Run(name+"/"+place, func(t *testing.T) {
				for path, body := range map[string]string{
					filepath.Join(home, protected): "alpha\n", filepath.Join(home, second): "alpha\nold\n",
					filepath.Join(folder, "notes.txt"): "beta\n", filepath.Join(folder, "edit.sed"): "s/alpha/beta/\n",
					filepath.Join(folder, "second.sed"): "w " + filepath.Join(home, second) + "\n",
				} {
					testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(path), 0o755))
					testutil.FailErr(t, "drop what the last case left", os.RemoveAll(path))
					testutil.FailErr(t, "drop its compressed form", os.RemoveAll(path+".gz"))
					testutil.FailErr(t, "seed file", os.WriteFile(path, []byte(body), 0o644))
				}
				model := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
					Pattern: "run the program", ToolCalls: []llm.MockToolCall{{ID: "program-1", Name: "command", Args: map[string]any{"command": action.command}}}, FollowUpText: "Done.",
				}}})
				s := p.withClientAt(t, folder, model, wire.CreateSessionRequest{}, "")
				s.h.SeedProgress(t, t.Context(), s.session)
				plans := allowEveryCard(t, s)
				var named []string
				for _, plan := range plans {
					named = append(named, plan.Presentation.Impact)
					for _, fact := range plan.Presentation.Cited {
						named = append(named, fact.Value)
					}
				}
				shown := strings.Join(named, "\n")
				for path, want := range action.after {
					place := home
					if path == "moved.txt" {
						place = folder
					} else if !strings.Contains(shown, path) {
						t.Errorf("%s changed and no approval named it", path)
					}
					requireFileState(t, filepath.Join(place, path), want)
				}
				if len(plans) != 1 {
					t.Errorf("%d approvals, want 1:\n%s", len(plans), shown)
				}
				if t.Failed() {
					t.Logf("outcome: %+v", s.outcome(t, "program-1"))
				}
			})
		}
	}
}
