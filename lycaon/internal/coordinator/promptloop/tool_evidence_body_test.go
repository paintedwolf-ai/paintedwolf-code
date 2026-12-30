package promptloop

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestEvidenceMatchesDeliveredToolBody(t *testing.T) {
	const limit = 4096
	const pending = "pending_feedback: review-438"
	sess := &api.Session{ID: "session", ProjectID: "project"}
	large := strings.Repeat("line of text ", 1200)
	for _, tc := range []struct {
		name, body string
		cut        bool
	}{
		{"opaque", large, true},
		{"structured", `{"path":"main.go","content":"` + large + `"}`, true},
		{"multiple additions", "observed\n\n" + pending, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			loop, _ := newFramingBoundaryPromptLoop(t, limit)
			call := api.ToolCall{ID: "read-1", Name: "read", Args: map[string]any{"path": "main.go"}}
			enricher := guidance.NewToolOutputEnricher(loadCoordinatorTestHintConfig(t), nil, nil)
			input := guidance.EnrichInput{
				Session: sess, Tool: call.Name, Output: tc.body,
				Args:  map[string]any{"_pending_feedback_line": pending},
				Facts: guidance.ToolResultFacts{}.WithCode(policycode.RepoMapEmpty),
			}
			result := enricher.Enrich(ctx, input)
			run := toolInvocation{invoked: true, content: result.Output, facts: result.Facts}
			if _, refused := loop.Batch.fitToolOutputToProjectedWire(ctx, sess, sess.ID, call, "answer", api.MessageOriginTool, tools.ToolContext{}, &run); refused {
				t.Fatal("deliverable tool result refused")
			}
			msg := loop.Tools.composeToolResultMessage(ctx, sess, sess.ID, call, "answer", api.MessageOriginTool, &run)
			var saved string
			loop.Batch.Tools.Deps.CommitEvidenceToolResult = func(_ context.Context, _ string, _ *api.Session, _ string, _ map[string]any, body, _ string) (string, string, error) {
				saved = body
				return "read#1", body, nil
			}
			testutil.FailErr(t, "commit", loop.Batch.enrichToolRow(ctx, sess.ID, sess, call.Name, call.Args, &msg, nil, true, run.outputBanner, nil))
			prefix := guidance.PrependHandleTag(saved, "read#1")
			notes, ok := strings.CutPrefix(msg.Content, prefix)
			if !ok || !strings.Contains(notes, pending) || !result.Facts.RenderedCode(policycode.RepoMapEmpty) ||
				msg.Content != msg.ToolResult.Content || toolWireProjectionBytes(msg) > limit {
				t.Fatalf("message does not preserve evidence and complete feedback: saved %d, message %d, notes %d", len(saved), len(msg.Content), len(notes))
			}
			if !tc.cut && saved != tc.body {
				t.Fatal("uncut evidence changed")
			}
			if tc.cut && (len(saved) == 0 || len(saved) >= len(tc.body) || strings.Contains(saved, pending) || !run.facts.HasCode(policycode.ToolOutputTruncated)) {
				t.Fatal("incorrect cut or host feedback in evidence")
			}
			if json.Valid([]byte(tc.body)) && !json.Valid([]byte(saved)) {
				t.Fatal("cut structured evidence is not JSON")
			}
		})
	}
}
