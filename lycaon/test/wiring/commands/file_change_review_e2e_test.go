package commands

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// A review rule asks once about every content change it covers, whatever the
// file's size or encoding and whatever moved the bytes. Nothing lands before
// the answer or after a rejection, and a rule for another path asks nothing.
func TestReviewRuleAsksAboutEveryContentChange(t *testing.T) {
	large := strings.Repeat("0123456789abcde\n", 5<<16)
	const latin = "caf\xe9\n"
	forms := []struct{ name, seed, source, command, want string }{
		{"append to a large file", large, "", "printf 'x\\n' >> a.txt", large + "x\n"},
		{"replace a large file", large, "", "printf 'x\\n' > a.txt", "x\n"},
		{"append to a file that is not UTF-8", latin, "", "printf 'x\\n' >> a.txt", latin + "x\n"},
		{"write bytes that are not UTF-8", latin, "", "printf 'th\\351\\n' > a.txt", "th\xe9\n"},
		{"copy a large file", "old\n", large, "cp b.src a.txt", large},
		{"move a file", "old\n", "new\n", "mv b.src a.txt", "new\n"},
		{"write text", "old\n", "", "printf 'new\\n' > a.txt", "new\n"},
	}
	answers := []struct {
		name, rulePath string
		approve, lands bool
		questions      int
	}{
		{"rejected", "a.txt", false, false, 1},
		{"approved", "a.txt", true, true, 1},
		{"rule for another path", "elsewhere/**", false, true, 0},
	}
	for _, form := range forms {
		for _, answer := range answers {
			t.Run(form.name+"/"+answer.name, func(t *testing.T) {
				run := newReviewPathRun(t, answer.rulePath, "", "a.txt", form.seed, form.command)
				if form.source != "" {
					testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(filepath.Dir(run.path), "b.src"), []byte(form.source), 0o644))
				}
				ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
				defer cancel()
				questions := run.promptAnswering(t, ctx, answer.approve, func() {
					if run.read(t) != form.seed {
						t.Error("the file changed before the answer")
					}
				})
				if questions != answer.questions {
					t.Errorf("asked %d questions, want %d", questions, answer.questions)
				}
				want := form.seed
				if answer.lands {
					want = form.want
				}
				if got := run.read(t); got != want {
					t.Errorf("the file holds %d bytes, want %d; the command said %s", len(got), len(want), run.lastToolResult(t))
				}
			})
		}
	}
}

// A review rule asks about each change. Silencing the approval rules' questions
// about the same file does not answer it.
func TestReviewRuleAsksWhenApprovalQuestionsAreSilenced(t *testing.T) {
	large := strings.Repeat("0123456789abcde\n", 5<<16)
	for _, approvals := range []string{"", "rules:\n  - category: write\n    pattern: a.txt\n    effect: ask\n"} {
		run := newReviewPathRun(t, "a.txt", "", "a.txt", large, "printf 'x\\n' >> a.txt")
		if approvals != "" {
			overlay := filepath.Join(filepath.Dir(run.path), settingsoverlay.DirName(), "approvals.yaml")
			testutil.FailErr(t, "write approval rule", os.WriteFile(overlay, []byte(approvals), 0o600))
		}
		quiets, ok := run.h.Sessions.ApprovalGate.(interface {
			PutAskQuiet(quiet hitl.AskQuiet, ttlSeconds int) (hitl.AskQuiet, bool)
		})
		if !ok {
			t.Fatalf("approval gate %T keeps no quiets", run.h.Sessions.ApprovalGate)
		}
		const key = "user_rule:write:a.txt"
		if _, created := quiets.PutAskQuiet(hitl.AskQuiet{ID: hitl.QuietRecordID(run.session, key, 0), ChatSessionID: run.session, Key: key}, 0); !created {
			t.Fatal("the quiet was not stored")
		}
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		if questions := run.promptAnswering(t, ctx, false, func() {}); questions != 1 {
			t.Errorf("approval rules %q: asked %d questions, want 1", approvals, questions)
		}
		cancel()
		if run.read(t) != large {
			t.Errorf("approval rules %q: the change landed without an answer", approvals)
		}
	}
}

func (r *reviewScopeRun) lastToolResult(t *testing.T) string {
	t.Helper()
	messages, err := r.h.Store.Transcript.GetMessages(t.Context(), r.session)
	testutil.FailErr(t, "read transcript", err)
	for _, message := range slices.Backward(messages) {
		if message.Role == wire.MessageRoleTool {
			return message.Content
		}
	}
	return ""
}

// promptAnswering runs one turn, gives every question the same answer and
// returns how many there were.
func (r *reviewScopeRun) promptAnswering(t *testing.T, ctx context.Context, approve bool, beforeAnswer func()) int {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := r.h.Sessions.Manager.Submissions.Prompt(ctx, r.session, "change it")
		done <- err
	}()
	answered := map[string]bool{}
	testutil.WaitFor(t, "the turn ends", func() bool {
		select {
		case err := <-done:
			testutil.FailErr(t, "prompt", err)
			return true
		case <-ctx.Done():
			t.Fatalf("the turn did not end: %v", ctx.Err())
		default:
		}
		pending, err := r.h.Sessions.Checkpoints.ListPending(ctx, r.session, nil)
		testutil.FailErr(t, "list pending checkpoints", err)
		for _, card := range pending {
			if answered[card.ID] {
				continue
			}
			answered[card.ID] = true
			beforeAnswer()
			if card.ToolApproval != nil {
				for _, option := range card.ToolApproval.Plan.Options {
					if option.ID != "approve_current_action" {
						t.Errorf("the review offers %q, an answer for more than this change", option.ID)
					}
				}
				if approve {
					_, err := r.h.Sessions.Checkpoints.(*hitl.Checkpoints).Authority.ResolveApprovalOption(r.h.OwnerCtx(t, ctx), r.session, card.ID, "approve_current_action")
					testutil.FailErr(t, "allow this change", err)
					continue
				}
			}
			decision := &hitl.DecisionResult{Approved: approve}
			var content *hitl.ContentApplyResolve
			if approve && card.ToolApproval != nil {
				decision.OptionID = card.ToolApproval.Plan.RecommendedOptionID
			}
			if card.Kind == wire.CheckpointKindContentApply {
				decision, content = nil, &hitl.ContentApplyResolve{Decision: wire.ContentApplyReject}
				if approve {
					content.Decision = wire.ContentApplyApprove
				}
			}
			_, err := r.h.Sessions.Checkpoints.ResolveCheckpoint(r.h.OwnerCtx(t, ctx), r.session, card.ID, card.Kind, decision, content)
			testutil.FailErr(t, "answer the question", err)
		}
		return false
	})
	return len(answered)
}
