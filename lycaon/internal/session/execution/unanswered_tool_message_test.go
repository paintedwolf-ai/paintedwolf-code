package execution

import (
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// What the host knows about an interrupted call decides what the model is told.
func TestInterruptedCallsReadDifferentlyByWhatIsKnown(t *testing.T) {
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load stock guidance", err)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	recovery := &Recovery{rejects: guidance.NewStaticRejectFormatter(hints)}
	told := map[string]string{}
	for name, invoked := range map[string]*bool{"did not run": new(false), "ran": new(true), "unknown": nil} {
		msg, err := recovery.unansweredToolMessage(t.Context(), invocation.UnansweredReceipt{
			SessionID: "session", AssistantMessageID: "assistant",
			Receipt: api.InvocationReceipt{
				ID: "receipt", Tool: "command", ToolCallID: "call",
				Status: api.InvocationStatusInterrupted, Invoked: invoked,
			},
		})
		testutil.FailErr(t, "answer the call", err)
		if msg.ToolResult == nil || msg.ToolResult.PrimaryCode() != policycode.ToolOwnerInterrupted.String() || msg.ToolResult.Invocation.Invoked != invoked {
			t.Fatalf("%s: result = %+v", name, msg.ToolResult)
		}
		for other, text := range told {
			if text == msg.Content {
				t.Fatalf("%q and %q read the same: %s", name, other, text)
			}
		}
		told[name] = msg.Content
	}
}
