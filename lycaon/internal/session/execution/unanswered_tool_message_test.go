package execution

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestUnansweredToolMessageRendersThreeInterruptedStates(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	invokedFalse := false
	invokedTrue := true

	cases := []struct {
		name    string
		invoked *bool
		want    string
		forbid  []string
	}{
		{
			name:    "not_started",
			invoked: &invokedFalse,
			want:    "before this tool started; it did not run.",
			forbid:  []string{"may have run", "result was not kept"},
		},
		{
			name:    "unknown",
			invoked: nil,
			want:    "in flight; it may have run.",
			forbid:  []string{"did not run", "result was not kept"},
		},
		{
			name:    "started",
			invoked: &invokedTrue,
			want:    "after this tool started; it ran, but its result was not kept.",
			forbid:  []string{"did not run", "may have run", "finished"},
		},
	}

	hints, err := guidance.LoadHintConfigStock()
	if err != nil {
		t.Fatalf("load stock hints: %v", err)
	}
	recovery := &Recovery{}
	if _, err := recovery.unansweredToolMessage(t.Context(), invocation.UnansweredReceipt{
		SessionID:          "s1",
		AssistantMessageID: "asst-1",
		Receipt: api.InvocationReceipt{
			ID:         "rec-missing-fmt",
			Tool:       "command",
			ToolCallID: "tc-missing-fmt",
			Status:     api.InvocationStatusInterrupted,
		},
	}); err == nil {
		t.Fatal("expected error when Recovery has no reject formatter")
	}
	recovery.SetRejectFormatter(guidance.NewStaticRejectFormatter(hints))
	rendered := make(map[string]string, len(cases))
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg, err := recovery.unansweredToolMessage(t.Context(), invocation.UnansweredReceipt{
				SessionID:          "s1",
				AssistantMessageID: "asst-1",
				Receipt: api.InvocationReceipt{
					ID:         "rec-" + tc.name,
					Tool:       "command",
					ToolCallID: "tc-" + tc.name,
					Status:     api.InvocationStatusInterrupted,
					Invoked:    tc.invoked,
				},
			})
			if err != nil {
				t.Fatalf("unansweredToolMessage(%s): %v", tc.name, err)
			}
			if !strings.Contains(msg.Content, tc.want) {
				t.Fatalf("content for %s missing %q:\n%s", tc.name, tc.want, msg.Content)
			}
			if !strings.Contains(msg.Content, "An interruption does not establish completion.") {
				t.Fatalf("content for %s missing completion disclaimer:\n%s", tc.name, msg.Content)
			}
			for _, bad := range tc.forbid {
				if strings.Contains(msg.Content, bad) {
					t.Fatalf("content for %s unexpectedly contained %q:\n%s", tc.name, bad, msg.Content)
				}
			}
			rendered[tc.name] = msg.Content
		})
	}
	if rendered["not_started"] == rendered["unknown"] ||
		rendered["not_started"] == rendered["started"] ||
		rendered["unknown"] == rendered["started"] {
		t.Fatalf("expected three distinct interrupted messages, got: %#v", rendered)
	}
}
