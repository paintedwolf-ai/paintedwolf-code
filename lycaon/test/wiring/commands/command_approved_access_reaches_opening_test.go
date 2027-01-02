package commands

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func optionForRung(t *testing.T, plan wire.ApprovalPlan, rung wire.ApprovalOptionRung) string {
	t.Helper()
	for _, opt := range plan.Options {
		if opt.Rung == rung && !opt.Disabled {
			return opt.ID
		}
	}
	t.Fatalf("approval rung %q missing from plan: %+v", rung, plan.Options)
	return ""
}

func runCommandWithCardHandler(t *testing.T, s *commandProgramSession, handle func(idx int, card wire.CheckpointEvent) (option string, folder bool)) []wire.CheckpointEvent {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- s.prompt(t.Context()) }()
	kind := wire.CheckpointKindToolApproval
	var checkpoints []wire.CheckpointEvent
	var runErr error
	testutil.WaitFor(t, "the command ends, answering its approvals", func() bool {
		select {
		case runErr = <-done:
			return true
		default:
		}
		pending, err := s.h.Sessions.Checkpoints.ListPending(t.Context(), s.session, &kind)
		if err != nil || len(pending) == 0 {
			return false
		}
		for _, checkpoint := range pending {
			idx := len(checkpoints)
			checkpoints = append(checkpoints, checkpoint)
			option, folder := handle(idx, checkpoint)
			if option == "decline" {
				_, err := s.h.Sessions.Checkpoints.ResolveCheckpoint(s.h.OwnerCtx(t, t.Context()), s.session, checkpoint.ID, kind, &hitl.DecisionResult{Approved: false}, nil)
				testutil.FailErr(t, "decline approval", err)
				continue
			}
			plan := checkpoint.ToolApproval.Plan
			switch option {
			case "recommended":
				option = plan.RecommendedOptionID
			case "once":
				option = optionForRung(t, plan, wire.ApprovalOptionRungOnce)
			case "chat":
				option = optionForRung(t, plan, wire.ApprovalOptionRungChat)
			case "day":
				option = optionForRung(t, plan, wire.ApprovalOptionRungDay)
			}
			_, err := s.h.Sessions.Checkpoints.(*hitl.Checkpoints).Authority.ResolveApprovalOptionBy(
				s.h.OwnerCtx(t, t.Context()), s.session, checkpoint.ID, option,
				hitl.HumanApproval().WithPathRungs(chosenPathRungs(plan, folder)),
			)
			testutil.FailErr(t, "answer approval", err)
		}
		return false
	})
	testutil.FailErr(t, "complete command", runErr)
	return checkpoints
}

// Reproduces the live-chat bug: writing an outside file with "Allow for this
// chat" and immediately feeding it to an external program via input redirect
// in the same command must open the file instead of refusing SURVEY_PATH_ESCAPE.
func TestApprovedOutputThenInputRedirectReachesTheOpening(t *testing.T) {
	outside := outsideCommandFolder(t)
	inFile := filepath.Join(outside, "win.txt")
	outFile := filepath.Join(outside, "win.out")
	script := "cat > '" + inFile + "' <<'EOF'\nalpha\nEOF\nexternal -- cat < '" + inFile + "' > '" + outFile + "'"

	s := newProgramHost(t, gate.PostureBalanced).program(t, script, "")
	cards := runCommandWithCardHandler(t, s, func(idx int, card wire.CheckpointEvent) (string, bool) {
		if idx >= 2 {
			t.Fatalf("unexpected extra approval card #%d: %+v", idx+1, card.ToolApproval.Plan)
		}
		return "chat", false
	})
	if len(cards) != 2 {
		t.Fatalf("approval cards = %d, want 2 (one for win.txt write, one for win.out write)", len(cards))
	}
	outcome := s.outcome(t, "program-1")
	if outcome.Status != 0 || outcome.Refusal != nil {
		t.Fatalf("command failed: status=%d refusal=%+v stderr=%q", outcome.Status, outcome.Refusal, outcome.Stderr)
	}
	data, err := os.ReadFile(outFile)
	testutil.FailErr(t, "read output file", err)
	if strings.TrimSpace(string(data)) != "alpha" {
		t.Fatalf("output file = %q, want alpha", string(data))
	}
}

func TestApprovedAccessReachesEveryOpening(t *testing.T) {
	type opener struct {
		name string
		cmd  func(file string) string
		want string
	}
	openers := []opener{
		{
			name: "input_redirect",
			cmd:  func(file string) string { return "cat < '" + file + "'" },
			want: "VAL=hello",
		},
		{
			name: "source",
			cmd:  func(file string) string { return "source '" + file + "'; printf '%s\\n' \"$VAL\"" },
			want: "hello",
		},
		{
			name: "native_cat",
			cmd:  func(file string) string { return "cat '" + file + "'" },
			want: "VAL=hello",
		},
		{
			name: "external_operand",
			cmd:  func(file string) string { return "external -- cat '" + file + "'" },
			want: "VAL=hello",
		},
	}

	t.Run("same_command_write_then_open", func(t *testing.T) {
		for _, answer := range []string{"once", "chat", "day", "never_ask"} {
			for _, op := range openers {
				t.Run(answer+"/"+op.name, func(t *testing.T) {
					p := newProgramHost(t, gate.PostureBalanced)
					if answer == "never_ask" {
						on := true
						testutil.FailErr(t, "enable never_ask", p.h.Server.Admin.Settings.Service.Approvals.PutGlobal(settings.ApprovalConfig{
							Posture:  gate.PostureBalanced,
							NeverAsk: &on,
						}))
					}
					outside := outsideCommandFolder(t)
					file := filepath.Join(outside, "shared.sh")
					script := "cat > '" + file + "' <<'EOF'\nVAL=hello\nEOF\n" + op.cmd(file)
					s := p.program(t, script, "")
					wantCards := 1
					if answer == "never_ask" {
						wantCards = 0
					}
					cards := runCommandWithCardHandler(t, s, func(idx int, card wire.CheckpointEvent) (string, bool) {
						if idx >= wantCards {
							t.Fatalf("unexpected extra card #%d (want %d): %+v", idx+1, wantCards, card.ToolApproval.Plan)
						}
						return answer, false
					})
					if len(cards) != wantCards {
						t.Fatalf("cards = %d, want %d; outcome = %+v", len(cards), wantCards, s.outcome(t, "program-1"))
					}
					outcome := s.outcome(t, "program-1")
					if outcome.Status != 0 || outcome.Refusal != nil || !strings.Contains(outcome.Stdout, op.want) {
						t.Fatalf("outcome = %+v, want stdout containing %q", outcome, op.want)
					}
				})
			}
		}
	})

	t.Run("earlier_command_write_then_open", func(t *testing.T) {
		for _, answer := range []string{"chat", "day", "never_ask"} {
			for _, op := range openers {
				t.Run(answer+"/"+op.name, func(t *testing.T) {
					p := newProgramHost(t, gate.PostureBalanced)
					if answer == "never_ask" {
						on := true
						testutil.FailErr(t, "enable never_ask", p.h.Server.Admin.Settings.Service.Approvals.PutGlobal(settings.ApprovalConfig{
							Posture:  gate.PostureBalanced,
							NeverAsk: &on,
						}))
					}
					outside := outsideCommandFolder(t)
					file := filepath.Join(outside, "earlier.sh")
					model := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{
						{
							Pattern:      "step one",
							ToolCalls:    []llm.MockToolCall{{ID: "write-1", Name: "command", Args: map[string]any{"command": "cat > '" + file + "' <<'EOF'\nVAL=hello\nEOF"}}},
							FollowUpText: "wrote",
						},
						{
							Pattern:      "step two",
							ToolCalls:    []llm.MockToolCall{{ID: "read-2", Name: "command", Args: map[string]any{"command": op.cmd(file)}}},
							FollowUpText: "read",
						},
					}})
					s := p.withClient(t, model, wire.CreateSessionRequest{}, "")
					s.h.SeedProgress(t, t.Context(), s.session)

					wantWriteCards := 1
					if answer == "never_ask" {
						wantWriteCards = 0
					}
					cards1 := runPromptWithCardHandler(t, s, "step one", func(idx int, card wire.CheckpointEvent) (string, bool) {
						if idx >= wantWriteCards {
							t.Fatalf("unexpected write card #%d: %+v", idx+1, card.ToolApproval.Plan)
						}
						return answer, false
					})
					if len(cards1) != wantWriteCards {
						t.Fatalf("write cards = %d, want %d", len(cards1), wantWriteCards)
					}
					cards2 := runPromptWithCardHandler(t, s, "step two", func(idx int, card wire.CheckpointEvent) (string, bool) {
						t.Fatalf("unexpected read card #%d after %s write grant: %+v", idx+1, answer, card.ToolApproval.Plan)
						return "decline", false
					})
					if len(cards2) != 0 {
						t.Fatalf("read cards = %d, want 0", len(cards2))
					}
					outcome := s.outcome(t, "read-2")
					if outcome.Status != 0 || outcome.Refusal != nil || !strings.Contains(outcome.Stdout, op.want) {
						t.Fatalf("second command outcome = %+v, want stdout containing %q", outcome, op.want)
					}
				})
			}
		}
	})

	t.Run("once_write_ends_with_command", func(t *testing.T) {
		p := newProgramHost(t, gate.PostureBalanced)
		outside := outsideCommandFolder(t)
		file := filepath.Join(outside, "once.sh")
		model := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{
			{
				Pattern:      "step one",
				ToolCalls:    []llm.MockToolCall{{ID: "write-1", Name: "command", Args: map[string]any{"command": "cat > '" + file + "' <<'EOF'\nVAL=hello\nEOF\ncat < '" + file + "'"}}},
				FollowUpText: "wrote and read",
			},
			{
				Pattern:      "step two",
				ToolCalls:    []llm.MockToolCall{{ID: "read-2", Name: "command", Args: map[string]any{"command": "cat < '" + file + "'"}}},
				FollowUpText: "read again",
			},
		}})
		s := p.withClient(t, model, wire.CreateSessionRequest{}, "")
		s.h.SeedProgress(t, t.Context(), s.session)

		cards1 := runPromptWithCardHandler(t, s, "step one", func(idx int, card wire.CheckpointEvent) (string, bool) {
			if idx > 0 {
				t.Fatalf("unexpected second card in same command after once write: %+v", card.ToolApproval.Plan)
			}
			return "once", false
		})
		if len(cards1) != 1 {
			t.Fatalf("step one cards = %d, want 1", len(cards1))
		}
		if out := s.outcome(t, "write-1"); out.Status != 0 || !strings.Contains(out.Stdout, "VAL=hello") {
			t.Fatalf("step one outcome = %+v", out)
		}
		cards2 := runPromptWithCardHandler(t, s, "step two", func(idx int, card wire.CheckpointEvent) (string, bool) {
			return "decline", false
		})
		if len(cards2) != 1 {
			t.Fatalf("step two cards = %d, want 1 (once write must end with its command)", len(cards2))
		}
		if out := s.outcome(t, "read-2"); out.Status == 0 || strings.Contains(out.Stdout, "VAL=hello") {
			t.Fatalf("declined second command should not read file: %+v", out)
		}
	})

	t.Run("nobody_wrote_existing_file_never_ask", func(t *testing.T) {
		p := newProgramHost(t, gate.PostureBalanced)
		on := true
		testutil.FailErr(t, "enable never_ask", p.h.Server.Admin.Settings.Service.Approvals.PutGlobal(settings.ApprovalConfig{
			Posture:  gate.PostureBalanced,
			NeverAsk: &on,
		}))
		outside := outsideCommandFolder(t)
		file := filepath.Join(outside, "preexisting.sh")
		testutil.FailErr(t, "seed file", os.WriteFile(file, []byte("VAL=hello\n"), 0o600))
		for _, op := range openers {
			t.Run(op.name, func(t *testing.T) {
				s := p.program(t, op.cmd(file), "")
				cards := runCommandWithCardHandler(t, s, func(idx int, card wire.CheckpointEvent) (string, bool) {
					t.Fatalf("unexpected card under never_ask: %+v", card.ToolApproval.Plan)
					return "decline", false
				})
				if len(cards) != 0 {
					t.Fatalf("cards = %d, want 0", len(cards))
				}
				outcome := s.outcome(t, "program-1")
				if outcome.Status != 0 || outcome.Refusal != nil || !strings.Contains(outcome.Stdout, op.want) {
					t.Fatalf("outcome = %+v, want stdout containing %q", outcome, op.want)
				}
			})
		}
	})
}

func TestRevokedApprovalStopsCountingBetweenOpenings(t *testing.T) {
	outside := outsideCommandFolder(t)
	file := filepath.Join(outside, "revoked.txt")
	gateFile := filepath.Join(outside, "barrier.txt")
	testutil.FailErr(t, "seed file", os.WriteFile(file, []byte("secret-line\n"), 0o600))

	for _, second := range []struct {
		name string
		cmd  string
	}{
		{"input_redirect", "cat < '" + file + "'"},
		{"native_cat", "cat '" + file + "'"},
		{"external_operand", "external -- cat '" + file + "'"},
	} {
		t.Run(second.name, func(t *testing.T) {
			p := newProgramHost(t, gate.PostureBalanced)
			// Command 1 approves file for this chat, then writes gateFile (which pauses
			// on a card where we revoke file's chat grant), then tries to open file again.
			script := "cat '" + file + "' && printf 'mid\\n' > '" + gateFile + "' && " + second.cmd
			s := p.program(t, script, "")
			cards := runCommandWithCardHandler(t, s, func(idx int, card wire.CheckpointEvent) (string, bool) {
				switch idx {
				case 0:
					// Approve first opening of file for this chat.
					return "chat", false
				case 1:
					// Barrier card for gateFile: revoke all chat grants for file before approving barrier!
					for _, g := range s.h.Server.Admin.Capabilities.Access.Gate.ListGrants(s.session) {
						if g.Predicate.Path != nil && strings.HasSuffix(g.Predicate.Path.Path, "revoked.txt") {
							removed, err := s.h.Server.Admin.Capabilities.Access.Gate.RevokeGrant(g.ID)
							testutil.FailErr(t, "revoke grant", err)
							if !removed {
								t.Fatalf("grant %s was not removed", g.ID)
							}
						}
					}
					return "once", false
				case 2:
					// Second opening of file MUST ask again after revocation; decline it.
					return "decline", false
				default:
					t.Fatalf("unexpected card #%d: %+v", idx+1, card.ToolApproval.Plan)
					return "decline", false
				}
			})
			if len(cards) != 3 {
				t.Fatalf("cards = %d, want 3 (initial chat grant, barrier, re-ask after revocation); outcome = %+v", len(cards), s.outcome(t, "program-1"))
			}
			outcome := s.outcome(t, "program-1")
			if outcome.Status == 0 {
				t.Fatalf("revoked opening should have been refused, got status 0 stdout=%q", outcome.Stdout)
			}
			if strings.Count(outcome.Stdout, "secret-line") != 1 {
				t.Fatalf("stdout = %q, want exactly one read before revocation", outcome.Stdout)
			}
		})
	}
}

func TestProtectedFileKeepsItsOwnJudgementUnderAncestorGrant(t *testing.T) {
	outside := outsideCommandFolder(t)
	sshDir := filepath.Join(outside, ".ssh")
	testutil.FailErr(t, "mkdir .ssh", os.MkdirAll(sshDir, 0o700))
	keyFile := filepath.Join(sshDir, "id_rsa")
	testutil.FailErr(t, "seed key", os.WriteFile(keyFile, []byte("PRIVATE-KEY-BODY\n"), 0o600))
	plainFile := filepath.Join(outside, "plain.txt")
	testutil.FailErr(t, "seed plain", os.WriteFile(plainFile, []byte("plain\n"), 0o600))

	prev := confine.SetKeyMaterialSource(func() confine.KeyMaterial {
		return confine.KeyMaterial{Paths: []string{sshDir + string(filepath.Separator)}}
	})
	t.Cleanup(func() { confine.SetKeyMaterialSource(prev) })

	for _, posture := range []gate.Posture{gate.PostureLight, gate.PostureBalanced} {
		t.Run(string(posture), func(t *testing.T) {
			p := newProgramHost(t, posture)
			// Approve the parent folder (outside) for this chat on plainFile, then try reading keyFile.
			script := "cat '" + plainFile + "' && cat < '" + keyFile + "'"
			s := p.program(t, script, "")
			cards := runCommandWithCardHandler(t, s, func(idx int, card wire.CheckpointEvent) (string, bool) {
				if idx == 0 {
					return "chat", true // grant ancestor folder
				}
				return "decline", false // decline protected key file
			})
			if len(cards) != 2 {
				t.Fatalf("cards = %d, want 2 (ancestor folder grant must not silently open protected key file); outcome = %+v", len(cards), s.outcome(t, "program-1"))
			}
			outcome := s.outcome(t, "program-1")
			if outcome.Status == 0 || strings.Contains(outcome.Stdout, "PRIVATE-KEY-BODY") {
				t.Fatalf("protected key file should not have been opened: %+v", outcome)
			}
		})
	}
}

func runPromptWithCardHandler(t *testing.T, s *commandProgramSession, prompt string, handle func(idx int, card wire.CheckpointEvent) (string, bool)) []wire.CheckpointEvent {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := s.h.Sessions.Service.Prompt(s.h.OwnerCtx(t, t.Context()), s.session, wire.PromptRequest{Text: prompt})
		done <- err
	}()
	kind := wire.CheckpointKindToolApproval
	var checkpoints []wire.CheckpointEvent
	var runErr error
	testutil.WaitFor(t, "prompt completes", func() bool {
		select {
		case runErr = <-done:
			return true
		default:
		}
		pending, err := s.h.Sessions.Checkpoints.ListPending(t.Context(), s.session, &kind)
		if err != nil || len(pending) == 0 {
			return false
		}
		for _, checkpoint := range pending {
			idx := len(checkpoints)
			checkpoints = append(checkpoints, checkpoint)
			option, folder := handle(idx, checkpoint)
			if option == "decline" {
				_, err := s.h.Sessions.Checkpoints.ResolveCheckpoint(s.h.OwnerCtx(t, t.Context()), s.session, checkpoint.ID, kind, &hitl.DecisionResult{Approved: false}, nil)
				testutil.FailErr(t, "decline approval", err)
				continue
			}
			plan := checkpoint.ToolApproval.Plan
			switch option {
			case "recommended":
				option = plan.RecommendedOptionID
			case "once":
				option = optionForRung(t, plan, wire.ApprovalOptionRungOnce)
			case "chat":
				option = optionForRung(t, plan, wire.ApprovalOptionRungChat)
			case "day":
				option = optionForRung(t, plan, wire.ApprovalOptionRungDay)
			}
			if !slices.ContainsFunc(plan.Options, func(c wire.ApprovalOption) bool { return c.ID == option }) {
				t.Fatalf("option %q not in plan %+v", option, plan)
			}
			_, err := s.h.Sessions.Checkpoints.(*hitl.Checkpoints).Authority.ResolveApprovalOptionBy(
				s.h.OwnerCtx(t, t.Context()), s.session, checkpoint.ID, option,
				hitl.HumanApproval().WithPathRungs(chosenPathRungs(plan, folder)),
			)
			testutil.FailErr(t, "answer approval", err)
		}
		return false
	})
	testutil.FailErr(t, "complete prompt", runErr)
	return checkpoints
}
