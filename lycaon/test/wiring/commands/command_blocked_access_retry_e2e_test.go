//go:build darwin || linux

package commands

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// The script opens its own output, so the host learns the path only from the
// refusal. Every outside path takes the same route.
func TestBlockedProgramWriteWaitsForItsAnswer(t *testing.T) {
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "on")
	t.Setenv("LYCAON_BYPASS_APPROVALS", "")
	testutil.FailErr(t, "require confined command execution", confine.RequireApplied(confine.Enforcing()))
	host := newProgramHost(t, gate.PostureBalanced)
	sharedTemp, err := os.MkdirTemp("/tmp", "paintedwolf-command-outside-*") //nolint:usetesting // The shared temp root is the case under test.
	testutil.FailErr(t, "shared temp folder", err)
	t.Cleanup(func() { _ = os.RemoveAll(sharedTemp) })
	for name, folder := range map[string]string{"home folder": outsideCommandFolder(t), "shared temp": sharedTemp} {
		for _, answer := range []string{"recommended", "decline"} {
			t.Run(name+"/"+answer, func(t *testing.T) {
				target := filepath.Join(fspath.CanonicalPath(folder), answer)
				args := map[string]any{"command": "external -- /bin/sh -c 'printf built > \"$1\"' build '" + target + "'"}
				s := host.withClient(t, llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{
					{Pattern: "retry the build", ToolCalls: []llm.MockToolCall{{ID: "program-2", Name: "command", Args: args}}, FollowUpText: "Done."},
					{Pattern: "run the program", ToolCalls: []llm.MockToolCall{{ID: "program-1", Name: "command", Args: args}}, FollowUpText: "Done."},
				}}), wire.CreateSessionRequest{}, "")
				s.h.SeedProgress(t, t.Context(), s.session)

				cards := runCommandWithApprovals(t, s, answer)
				subjects := cards[0].ToolApproval.Plan.PathSubjects
				if len(subjects) != 1 || subjects[0].Path != target || subjects[0].Access != wire.ApprovalPathAccessWrite {
					t.Fatalf("card subjects = %+v, want the refused write", subjects)
				}
				want, other := policycode.SandboxAccessApproved, policycode.SandboxAccessDeclined
				if answer == "decline" {
					want, other = other, want
				}
				result := rawToolResult(t, s.h, s.session, "program-1")
				if !strings.Contains(result, want.String()) || strings.Contains(result, other.String()) || strings.Contains(result, policycode.SandboxTryWriteRoot.String()) {
					t.Fatalf("the blocked call did not carry only its answer: %s", result)
				}
				if answer == "decline" {
					if _, err := os.Lstat(target); !os.IsNotExist(err) {
						t.Fatalf("declined write reached the host: %v", err)
					}
					return
				}
				_, err := s.h.Sessions.Manager.Submissions.Prompt(t.Context(), s.session, "retry the build")
				testutil.FailErr(t, "retry", err)
				kind := wire.CheckpointKindToolApproval
				pending, err := s.h.Sessions.Checkpoints.ListPending(t.Context(), s.session, &kind)
				testutil.FailErr(t, "list cards after the retry", err)
				if got := s.outcome(t, "program-2"); got.Status != 0 || len(pending) != 0 {
					t.Fatalf("the approved retry was held again: outcome=%+v cards=%+v", got, pending)
				}
				data, err := os.ReadFile(target)
				testutil.FailErr(t, "read built file", err)
				if !slices.Equal(data, []byte("built")) {
					t.Fatalf("built file = %q", data)
				}
			})
		}
	}
}
