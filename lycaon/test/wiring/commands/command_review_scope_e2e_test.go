package commands

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/test/wiring"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// A stored review rule names a mutating tool. It holds the changes that tool
// makes, a rule for a retired editing operation holds the command that replaced
// it, and a rule for another tool holds neither.
func TestReviewRuleScopedToAToolHoldsItsChanges(t *testing.T) {
	const sed, yq = "sed -i s/old/new/ a.txt", "yq -i '.a = 2' a.json"
	forms := []struct{ tool, other, file, seed, command string }{
		{"write", "restore_version", "a.txt", "old\n", sed},
		{"edit", "restore_version", "a.txt", "old\n", sed},
		{"replace_lines", "restore_version", "a.txt", "old\n", sed},
		{"jq_edit", "restore_version", "a.json", "{\"a\":1}\n", yq},
	}
	for _, form := range forms {
		t.Run(form.tool+"/held", func(t *testing.T) {
			run := newReviewScopeRun(t, form.tool, form.file, form.seed, form.command)
			done := make(chan error, 1)
			go func() {
				_, err := run.h.Sessions.Manager.Submissions.Prompt(t.Context(), run.session, "change it")
				done <- err
			}()
			const kind = wire.CheckpointKindContentApply
			card := wiring.WaitForCard(t.Context(), t, run.h, run.session, kind, done).ID
			if got := run.read(t); got != form.seed {
				t.Fatalf("file changed before the decision: %q", got)
			}
			_, err := run.h.Sessions.Checkpoints.ResolveCheckpoint(run.h.OwnerCtx(t, t.Context()), run.session, card, kind, nil, &hitl.ContentApplyResolve{
				Decision: wire.ContentApplyReject,
			})
			testutil.FailErr(t, "reject the change", err)
			testutil.FailErr(t, "prompt", <-done)
			if got := run.read(t); got != form.seed {
				t.Fatalf("rejected change landed: %q", got)
			}
		})
		t.Run(form.tool+"/other_tool_rule", func(t *testing.T) {
			run := newReviewScopeRun(t, form.other, form.file, form.seed, form.command)
			_, err := run.h.Sessions.Manager.Submissions.Prompt(t.Context(), run.session, "change it")
			testutil.FailErr(t, "prompt", err)
			if got := run.read(t); got == form.seed {
				t.Fatalf("a rule for %s held %s", form.other, form.tool)
			}
		})
	}
}

// A rule with no tool holds every form, including one whose operation is not itself
// a content mutation.
func TestReviewRuleWithoutAToolHoldsAQueryPublication(t *testing.T) {
	run := newReviewScopeRun(t, "", "a.yaml", "a: 1\n", "yq -i '.a = 2' a.yaml")
	done := make(chan error, 1)
	go func() {
		_, err := run.h.Sessions.Manager.Submissions.Prompt(t.Context(), run.session, "change it")
		done <- err
	}()
	const kind = wire.CheckpointKindContentApply
	card := wiring.WaitForCard(t.Context(), t, run.h, run.session, kind, done).ID
	_, err := run.h.Sessions.Checkpoints.ResolveCheckpoint(run.h.OwnerCtx(t, t.Context()), run.session, card, kind, nil, &hitl.ContentApplyResolve{
		Decision: wire.ContentApplyReject,
	})
	testutil.FailErr(t, "reject the change", err)
	testutil.FailErr(t, "prompt", <-done)
	if got := run.read(t); got != "a: 1\n" {
		t.Fatalf("rejected change landed: %q", got)
	}
}

// Restoring an older version changes the file's text, so a rule about a path or
// about writing holds it like any other change.
func TestReviewRuleHoldsARestoredVersion(t *testing.T) {
	const kind = wire.CheckpointKindContentApply
	for _, tc := range []struct {
		rule     string
		decision wire.ContentApplyDecision
		want     string
	}{
		{"", wire.ContentApplyReject, "new\n"},
		{"", wire.ContentApplyApprove, "old\n"},
		{toolcontract.ToolWrite, wire.ContentApplyReject, "new\n"},
	} {
		t.Run(tc.rule+"/"+string(tc.decision), func(t *testing.T) {
			run := newReviewScopeRun(t, tc.rule, "a.txt", "old\n", "sed -i s/old/new/ a.txt")
			run.script.Steps = append(run.script.Steps, wiring.CitableStep{Command: "cat a.txt"},
				wiring.CitableStep{Tool: "restore_version", Args: map[string]any{"path": "a.txt"}})
			done := make(chan error, 1)
			go func() {
				_, err := run.h.Sessions.Manager.Submissions.Prompt(t.Context(), run.session, "change it and restore it")
				done <- err
			}()
			decide := func(tool string, decision wire.ContentApplyDecision) {
				t.Helper()
				card := wiring.WaitForCard(t.Context(), t, run.h, run.session, kind, done)
				if card.ContentApply == nil || card.ContentApply.Tool != tool {
					t.Fatalf("the card is about %+v, want %s", card.ContentApply, tool)
				}
				_, err := run.h.Sessions.Checkpoints.ResolveCheckpoint(run.h.OwnerCtx(t, t.Context()), run.session, card.ID, kind, nil,
					&hitl.ContentApplyResolve{Decision: decision})
				testutil.FailErr(t, "decide the change", err)
			}
			decide("write", wire.ContentApplyApprove)
			decide("restore_version", tc.decision)
			testutil.FailErr(t, "prompt", <-done)
			if got := run.read(t); got != tc.want {
				t.Fatalf("after the decision the file holds %q, want %q", got, tc.want)
			}
		})
	}
}

type reviewScopeRun struct {
	h       *wiring.Harness
	script  *wiring.CitableScriptLLM
	session string
	path    string
}

func (r *reviewScopeRun) read(t *testing.T) string {
	t.Helper()
	body, err := os.ReadFile(r.path)
	testutil.FailErr(t, "read file", err)
	return string(body)
}

func newReviewScopeRun(t *testing.T, ruleTool, file, seed, command string) *reviewScopeRun {
	t.Helper()
	dir := t.TempDir()
	overlay := filepath.Join(dir, settingsoverlay.DirName())
	testutil.FailErr(t, "create overlay", os.MkdirAll(overlay, 0o755))
	rule := "review_paths:\n  - path: '**'\n"
	if ruleTool != "" {
		rule += "    tool: " + ruleTool + "\n"
	}
	testutil.FailErr(t, "write review rule", os.WriteFile(filepath.Join(overlay, "review.yaml"), []byte(rule), 0o600))
	path := filepath.Join(dir, file)
	testutil.FailErr(t, "seed file", os.WriteFile(path, []byte(seed), 0o644))
	script := &wiring.CitableScriptLLM{Steps: []wiring.CitableStep{{Command: command}}}
	h := wiring.BuildForTest(t, wiring.WithLLMClient(script))
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create session", err)
	wiring.AttachDefaultAmbient(t, h, t.Context(), sess.ID)
	h.SeedProgress(t, t.Context(), sess.ID)
	h.SeedDeliveredEditorReads(t, sess.ID, file)
	return &reviewScopeRun{h: h, script: script, session: sess.ID, path: path}
}
