package commands

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/test/wiring"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// A stored review rule names a mutating tool. Each live command form that
// publishes file content reaches review under the write identity, so a rule
// scoped to write holds the change and a rule for another tool does not.
func TestReviewRuleScopedToAToolHoldsItsCommandForm(t *testing.T) {
	forms := []struct{ name, tool, other, file, seed, wantAfter, command string }{
		{"redirect", "write", "content_apply", "a.txt", "old\n", "new\n", "printf 'new\\n' > a.txt"},
		{"tee", "write", "content_apply", "a.txt", "old\n", "new\n", "printf 'new\\n' | tee a.txt"},
		{"sed_in_place", "write", "content_apply", "a.txt", "old\n", "new\n", "sed -i 's/old/new/' a.txt"},
		{"yq_in_place", "write", "content_apply", "a.json", "{\"a\":1}\n", "{\"a\":2}\n", "yq -i '.a = 2' a.json"},
		{"patch", "write", "content_apply", "a.txt", "old\n", "new\n", "printf -- '--- a.txt\\n+++ a.txt\\n@@ -1 +1 @@\\n-old\\n+new\\n' | patch -p0"},
	}
	editors := toolcontract.RetiredEditors()
	for i, form := range forms {
		// A stored rule may name write or a retired editor; both hold an edit.
		rule := editors[i%len(editors)]
		if form.name == "redirect" {
			rule = form.tool
		}
		t.Run(form.name+"/held", func(t *testing.T) {
			run := newReviewScopeRun(t, rule, form.file, form.seed, form.command)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := run.h.Sessions.Manager.Submissions.Prompt(ctx, run.session, "change it")
				done <- err
			}()
			kind := wire.CheckpointKindContentApply
			card := awaitContentApplyCard(t, ctx, run.h, run.session, done)
			if card.ContentApply == nil || card.ContentApply.Tool != form.tool ||
				!strings.HasSuffix(card.ContentApply.Path, form.file) ||
				!contentMatches(t, form.file, card.ContentApply.After, form.wantAfter) {
				t.Fatalf("content_apply payload = %+v, want tool=%q path ending %q after=%q",
					card.ContentApply, form.tool, form.file, form.wantAfter)
			}
			if got := run.read(t); got != form.seed {
				t.Fatalf("file changed before the decision: %q", got)
			}
			_, err := run.h.Sessions.Checkpoints.ResolveCheckpoint(run.h.OwnerCtx(t, ctx), run.session, card.ID, kind, nil, &hitl.ContentApplyResolve{
				Decision: wire.ContentApplyReject,
			})
			testutil.FailErr(t, "reject the change", err)
			awaitTurnDone(t, ctx, done)
			if got := run.read(t); got != form.seed {
				t.Fatalf("rejected change landed: %q", got)
			}
		})
		t.Run(form.name+"/other_tool_rule", func(t *testing.T) {
			run := newReviewScopeRun(t, form.other, form.file, form.seed, form.command)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			_, err := run.h.Sessions.Manager.Submissions.Prompt(ctx, run.session, "change it")
			testutil.FailErr(t, "prompt", err)
			pending, listErr := run.h.Sessions.Checkpoints.ListPending(ctx, run.session, nil)
			testutil.FailErr(t, "list pending checkpoints", listErr)
			if len(pending) != 0 {
				t.Fatalf("nonmatching rule %s left pending checkpoints: %+v", form.other, pending)
			}
			if got := run.read(t); !contentMatches(t, form.file, got, form.wantAfter) {
				t.Fatalf("nonmatching rule %s for %s (%s): file content = %q, want %q", form.other, form.name, form.tool, got, form.wantAfter)
			}
		})
	}
}

// A rule with no tool holds every form, including one whose operation is not itself
// a content mutation.
func TestReviewRuleWithoutAToolHoldsAQueryPublication(t *testing.T) {
	run := newReviewScopeRun(t, "", "a.yaml", "a: 1\n", "yq -i '.a = 2' a.yaml")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := run.h.Sessions.Manager.Submissions.Prompt(ctx, run.session, "change it")
		done <- err
	}()
	kind := wire.CheckpointKindContentApply
	card := awaitContentApplyCard(t, ctx, run.h, run.session, done)
	if card.ContentApply == nil || card.ContentApply.Tool != "write" ||
		!strings.HasSuffix(card.ContentApply.Path, "a.yaml") ||
		strings.TrimSpace(card.ContentApply.After) != "a: 2" {
		t.Fatalf("wildcard content_apply payload = %+v, want tool=write path ending a.yaml after=\"a: 2\"", card.ContentApply)
	}
	_, err := run.h.Sessions.Checkpoints.ResolveCheckpoint(run.h.OwnerCtx(t, ctx), run.session, card.ID, kind, nil, &hitl.ContentApplyResolve{
		Decision: wire.ContentApplyReject,
	})
	testutil.FailErr(t, "reject the change", err)
	awaitTurnDone(t, ctx, done)
	if got := run.read(t); got != "a: 1\n" {
		t.Fatalf("rejected change landed: %q", got)
	}
}

func awaitContentApplyCard(t *testing.T, ctx context.Context, h *wiring.Harness, session string, done <-chan error) wire.CheckpointEvent {
	t.Helper()
	var card wire.CheckpointEvent
	testutil.WaitFor(t, "the content apply card is pending", func() bool {
		select {
		case err := <-done:
			testutil.FailErr(t, "prompt", err)
			t.Fatal("the turn ended without a content_apply card")
		case <-ctx.Done():
			t.Fatalf("timed out waiting for content_apply card: %v", ctx.Err())
		default:
		}
		allPending, err := h.Sessions.Checkpoints.ListPending(ctx, session, nil)
		testutil.FailErr(t, "list pending checkpoints", err)
		if len(allPending) == 0 {
			return false
		}
		if len(allPending) != 1 || allPending[0].Kind != wire.CheckpointKindContentApply {
			t.Fatalf("expected exactly 1 content_apply checkpoint, got %d: %+v", len(allPending), allPending)
		}
		card = allPending[0]
		return true
	})
	return card
}

func awaitTurnDone(t *testing.T, ctx context.Context, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		testutil.FailErr(t, "prompt", err)
	case <-ctx.Done():
		t.Fatalf("timed out waiting for turn completion after checkpoint resolution: %v", ctx.Err())
	}
}

func contentMatches(t *testing.T, file, got, want string) bool {
	t.Helper()
	if strings.HasSuffix(file, ".json") {
		var gotVal, wantVal any
		if err := json.Unmarshal([]byte(got), &gotVal); err != nil {
			t.Fatalf("parse got JSON %q: %v", got, err)
		}
		if err := json.Unmarshal([]byte(want), &wantVal); err != nil {
			t.Fatalf("parse want JSON %q: %v", want, err)
		}
		return reflect.DeepEqual(gotVal, wantVal)
	}
	return got == want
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
	run := newReviewPathRun(t, "**", ruleTool, file, seed, command)
	run.h.SeedDeliveredEditorReads(t, run.session, file)
	return run
}

func newReviewPathRun(t *testing.T, rulePath, ruleTool, file, seed, command string) *reviewScopeRun {
	t.Helper()
	dir := t.TempDir()
	overlay := filepath.Join(dir, settingsoverlay.DirName())
	testutil.FailErr(t, "create overlay", os.MkdirAll(overlay, 0o755))
	rule := "review_paths:\n  - path: '" + rulePath + "'\n"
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
	return &reviewScopeRun{h: h, session: sess.ID, path: path}
}
