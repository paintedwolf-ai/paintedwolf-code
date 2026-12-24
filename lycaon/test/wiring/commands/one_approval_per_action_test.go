package commands

import (
	"os"
	"path/filepath"
	"strings"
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
			plans = append(plans, plan)
			_, err := s.h.Sessions.Checkpoints.(*hitl.Checkpoints).Authority.ResolveApprovalOptionBy(s.h.OwnerCtx(t, t.Context()), s.session, checkpoint.ID,
				onceOptionID(plan), hitl.HumanApproval().WithPathRungs(chosenPathRungs(plan, false)))
			testutil.FailErr(t, "answer approval", err)
		}
		return false
	})
	return plans
}

// A person answers one action once: the approval of a command holds for the
// files it named, also when a script names one of them.
func TestOneActionAsksOnce(t *testing.T) {
	home := outsideCommandFolder(t)
	t.Setenv("HOME", home)
	project := outsideCommandFolder(t)
	p := newProgramHost(t, gate.PostureBalanced)
	const protected, second = ".ssh/config", ".ssh/authorized_keys"
	for name, action := range map[string]string{
		"edit in place":              "sed -i 's/alpha/beta/' ~/.ssh/config",
		"copy onto":                  "cp notes.txt ~/.ssh/config",
		"redirect":                   "echo beta > ~/.ssh/config",
		"remove":                     "rm ~/.ssh/config",
		"move away":                  "mv ~/.ssh/config moved.txt",
		"change mode":                "chmod 700 ~/.ssh/config",
		"script from a file":         "sed -i -f edit.sed ~/.ssh/config",
		"two files":                  "sed -i 's/alpha/beta/' ~/.ssh/config ~/.ssh/authorized_keys",
		"script names a second file": "sed -n -f second.sed ~/.ssh/config",
	} {
		for place, folder := range map[string]string{"inside the folder": home, "outside the folder": project} {
			t.Run(name+"/"+place, func(t *testing.T) {
				for path, body := range map[string]string{
					filepath.Join(home, protected): "alpha\n", filepath.Join(home, second): "alpha\n",
					filepath.Join(folder, "notes.txt"): "beta\n", filepath.Join(folder, "edit.sed"): "s/alpha/beta/\n",
					filepath.Join(folder, "second.sed"): "w " + filepath.Join(home, second) + "\n",
				} {
					testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(path), 0o755))
					testutil.FailErr(t, "seed file", os.WriteFile(path, []byte(body), 0o644))
				}
				model := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
					Pattern: "run the program", ToolCalls: []llm.MockToolCall{{ID: "program-1", Name: "command", Args: map[string]any{"command": action}}}, FollowUpText: "Done.",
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
				if name == "script names a second file" && !strings.Contains(shown, second) {
					t.Errorf("no approval names %s", second)
				}
				for _, rel := range []string{protected, second} {
					body, err := os.ReadFile(filepath.Join(home, rel))
					if (err != nil || string(body) != "alpha\n") && !strings.Contains(shown, rel) {
						t.Errorf("%s changed and no approval named it", rel)
					}
				}
				if len(plans) != 1 {
					t.Errorf("%d approvals, want 1:\n%s", len(plans), shown)
				}
			})
		}
	}
}
