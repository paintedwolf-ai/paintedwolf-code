package commands

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// A path rule holds what a command writes whatever its size or kind: content
// without a comparison gets one card for the whole file, and nothing lands
// before the decision.
func TestReviewRuleHoldsContentWithoutAComparison(t *testing.T) {
	large := strings.Repeat("0123456789abcde\n", 300_000)
	utf16 := "\xff\xfeo\x00l\x00d\x00\n\x00"
	for _, tc := range []struct {
		name, seed, command, want string
		reason                    wire.ContentApplyUncomparedReason
	}{
		{"large", "old\n", "cat source.txt > target.txt", large, wire.ContentApplyUncomparedTooLarge},
		{"large_append", "old\n", "cat source.txt >> target.txt", "old\n" + large, wire.ContentApplyUncomparedTooLarge},
		{"binary", "old\n", `printf '\000\001\377' > target.txt`, "\x00\x01\xff", wire.ContentApplyUncomparedNotText},
		{"append_to_binary", "\x00\x01\xff", "echo more >> target.txt", "\x00\x01\xffmore\n", wire.ContentApplyUncomparedNotText},
		{"encoding", utf16, "echo old > target.txt", "old\n", wire.ContentApplyUncomparedSameText},
	} {
		for _, decision := range []wire.ContentApplyDecision{wire.ContentApplyReject, wire.ContentApplyApprove} {
			t.Run(tc.name+"/"+string(decision), func(t *testing.T) {
				run := newReviewScopeRun(t, "", "note.txt", "note\n", tc.command)
				dir := filepath.Dir(run.path)
				run.path = filepath.Join(dir, "target.txt")
				testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(dir, "source.txt"), []byte(large), 0o644))
				testutil.FailErr(t, "seed target", os.WriteFile(run.path, []byte(tc.seed), 0o644))
				done := make(chan error, 1)
				go func() {
					_, err := run.h.Sessions.Manager.Submissions.Prompt(t.Context(), run.session, "write it")
					done <- err
				}()
				card := wiring.WaitForCard(t.Context(), t, run.h, run.session, wire.CheckpointKindContentApply, done)
				content := card.ContentApply
				if content == nil || content.Uncompared == nil || len(content.Hunks) != 0 || content.Path != "target.txt" {
					t.Fatalf("the card shows %.300v, want a change of target.txt without a comparison", content)
				}
				got := *content.Uncompared
				if got.Reason != tc.reason || got.BeforeBytes == nil || *got.BeforeBytes != int64(len(tc.seed)) || got.AfterBytes != int64(len(tc.want)) {
					t.Fatalf("the card says %+v, want %s from %d to %d bytes", got, tc.reason, len(tc.seed), len(tc.want))
				}
				if run.read(t) != tc.seed {
					t.Fatal("the file changed before the decision")
				}
				_, err := run.h.Sessions.Checkpoints.ResolveCheckpoint(run.h.OwnerCtx(t, t.Context()), run.session, card.ID,
					wire.CheckpointKindContentApply, nil, &hitl.ContentApplyResolve{Decision: decision})
				testutil.FailErr(t, "decide the change", err)
				testutil.FailErr(t, "prompt", <-done)
				want := tc.want
				if decision == wire.ContentApplyReject {
					want = tc.seed
				}
				if got := run.read(t); got != want {
					t.Fatalf("after %s the file holds %d bytes, want %d", decision, len(got), len(want))
				}
			})
		}
	}
}

// Removing a file asks once, at the same place with the same card, whether a
// command or the restore of an earlier state removes it.
func TestReviewRuleAsksAboutEveryRemovalAlike(t *testing.T) {
	for _, tc := range []struct{ name, command string }{
		{"rm", "rm new.txt"},
		{"restore_version", ""},
	} {
		for _, approve := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/approved=%v", tc.name, approve), func(t *testing.T) {
				run := newReviewScopeRun(t, "", "note.txt", "note\n", "echo new > new.txt")
				removal := wiring.CitableStep{Command: tc.command}
				if tc.command == "" {
					removal = wiring.CitableStep{Tool: "restore_version", Args: map[string]any{"path": "new.txt"}}
				}
				run.script.Steps = append(run.script.Steps, removal)
				path := filepath.Join(filepath.Dir(run.path), "new.txt")
				done := make(chan error, 1)
				go func() {
					_, err := run.h.Sessions.Manager.Submissions.Prompt(t.Context(), run.session, "write it and take it back")
					done <- err
				}()
				ctx := run.h.OwnerCtx(t, t.Context())
				created := wiring.WaitForCard(ctx, t, run.h, run.session, wire.CheckpointKindContentApply, done)
				_, err := run.h.Sessions.Checkpoints.ResolveCheckpoint(ctx, run.session, created.ID, created.Kind, nil,
					&hitl.ContentApplyResolve{Decision: wire.ContentApplyApprove})
				testutil.FailErr(t, "approve the new file", err)
				card := wiring.WaitForCard(ctx, t, run.h, run.session, wire.CheckpointKindToolApproval, done)
				if _, err := os.Stat(path); err != nil {
					t.Fatalf("the file left before the decision: %v", err)
				}
				decision := &hitl.DecisionResult{Approved: approve}
				if approve {
					plan := card.ToolApproval.Plan
					at := slices.IndexFunc(plan.Options, func(o wire.ApprovalOption) bool { return o.Rung == wire.ApprovalOptionRungOnce && !o.Disabled })
					if at < 0 {
						t.Fatalf("the card offers no single approval: %+v", plan.Options)
					}
					decision.OptionID, decision.PathRungs = plan.Options[at].ID, make([]int, len(plan.PathSubjects))
				}
				_, err = run.h.Sessions.Checkpoints.ResolveCheckpoint(ctx, run.session, card.ID, card.Kind, decision, nil)
				testutil.FailErr(t, "decide the removal", err)
				testutil.FailErr(t, "prompt", <-done)
				if _, err := os.Stat(path); os.IsNotExist(err) != approve {
					t.Fatalf("the file after the decision: %v", err)
				}
			})
		}
	}
}
