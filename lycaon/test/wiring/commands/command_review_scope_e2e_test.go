package commands

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/test/wiring"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// A stored review rule names a mutating tool. Each live command form that
// publishes file content reaches review under the write identity, so a rule
// scoped to write holds the change and a rule for another tool does not.
func TestReviewRuleScopedToAToolHoldsItsCommandForm(t *testing.T) {
	forms := []struct{ name, tool, other, file, seed, command string }{
		{"tee", "write", "content_apply", "a.txt", "old\n", "printf 'new\\n' | tee a.txt"},
		{"sed_in_place", "write", "content_apply", "a.txt", "old\n", "sed -i 's/old/new/' a.txt"},
		{"yq_in_place", "write", "content_apply", "a.json", "{\"a\":1}\n", "yq -i '.a = 2' a.json"},
		{"patch", "write", "content_apply", "a.txt", "old\n", "printf -- '--- a.txt\\n+++ a.txt\\n@@ -1 +1 @@\\n-old\\n+new\\n' | patch -p0"},
	}
	for _, form := range forms {
		t.Run(form.name+"/held", func(t *testing.T) {
			run := newReviewScopeRun(t, form.tool, form.file, form.seed, form.command)
			done := make(chan error, 1)
			go func() {
				_, err := run.h.Sessions.Manager.Submissions.Prompt(t.Context(), run.session, "change it")
				done <- err
			}()
			kind := wire.CheckpointKindContentApply
			card := awaitContentApplyCard(t, run.h, run.session, done)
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
		t.Run(form.name+"/other_tool_rule", func(t *testing.T) {
			run := newReviewScopeRun(t, form.other, form.file, form.seed, form.command)
			_, err := run.h.Sessions.Manager.Submissions.Prompt(t.Context(), run.session, "change it")
			testutil.FailErr(t, "prompt", err)
			if got := run.read(t); got == form.seed {
				t.Fatalf("a rule for %s held %s (%s)", form.other, form.name, form.tool)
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
	kind := wire.CheckpointKindContentApply
	card := awaitContentApplyCard(t, run.h, run.session, done)
	_, err := run.h.Sessions.Checkpoints.ResolveCheckpoint(run.h.OwnerCtx(t, t.Context()), run.session, card, kind, nil, &hitl.ContentApplyResolve{
		Decision: wire.ContentApplyReject,
	})
	testutil.FailErr(t, "reject the change", err)
	testutil.FailErr(t, "prompt", <-done)
	if got := run.read(t); got != "a: 1\n" {
		t.Fatalf("rejected change landed: %q", got)
	}
}

func awaitContentApplyCard(t *testing.T, h *wiring.Harness, session string, done <-chan error) string {
	t.Helper()
	var card string
	testutil.WaitFor(t, "the content apply card is pending", func() bool {
		select {
		case err := <-done:
			testutil.FailErr(t, "prompt", err)
			t.Fatal("the turn ended without a content_apply card")
		default:
		}
		allPending, err := h.Sessions.Checkpoints.ListPending(t.Context(), session, nil)
		if err != nil || len(allPending) == 0 {
			return false
		}
		for _, cp := range allPending {
			if cp.Kind == wire.CheckpointKindContentApply {
				card = cp.ID
				return true
			}
		}
		t.Fatalf("unexpected pending checkpoint(s) instead of content_apply: %+v", allPending)
		return false
	})
	return card
}

type reviewScopeRun struct {
	h       *wiring.Harness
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
	return &reviewScopeRun{h: h, session: sess.ID, path: path}
}
