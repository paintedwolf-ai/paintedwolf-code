package toolpresentation

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestPlanToolStashReplayInjectsBlock(t *testing.T) {
	stash := NewStash()
	blockS1C1 := ">>> Spec posture blocked\nCode: SPEC_POSTURE_STUB_REQUIRED\nsess-1 call-1"
	blockS1C2 := ">>> Spec posture blocked\nCode: SPEC_POSTURE_STUB_REQUIRED\nsess-1 call-2"
	blockS2C1 := ">>> Spec posture blocked\nCode: SPEC_POSTURE_STUB_REQUIRED\nsess-2 call-1"
	stash.Put("sess-1", "call-1", "SPEC_POSTURE_STUB_REQUIRED", blockS1C1)
	stash.Put("sess-1", "call-2", "SPEC_POSTURE_STUB_REQUIRED", blockS1C2)
	stash.Put("sess-2", "call-1", "SPEC_POSTURE_STUB_REQUIRED", blockS2C1)

	origResult := &api.ToolResult{Outcome: api.ToolResultOutcomeCompleted, Content: "original-result"}
	rejectedResult := &api.ToolResult{Outcome: api.ToolResultOutcomeRejected, Content: "rejected-result"}
	history := []api.Message{
		{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{
			{ID: "call-1", Name: "write"},
			{ID: "call-2", Name: "edit"},
			{ID: "call-3", Name: "write"},
		}},
		{Role: api.MessageRoleTool, Content: "", ToolResult: origResult},
		{Role: api.MessageRoleTool, Content: ""},
		{Role: api.MessageRoleTool, Content: "rejected-result", ToolResult: rejectedResult},
	}
	stash.Put("sess-1", "call-3", "SPEC_POSTURE_STUB_REQUIRED", "should-not-overwrite-rejected")

	out1 := EnrichHistory("sess-1", history, stash)
	if out1[1].Content != blockS1C1 || out1[1].ToolResult == nil || out1[1].ToolResult.Content != blockS1C1 {
		t.Fatalf("sess-1 call-1 replay = (%q, %+v), want %q", out1[1].Content, out1[1].ToolResult, blockS1C1)
	}
	if origResult.Content != "original-result" {
		t.Fatalf("EnrichHistory mutated caller ToolResult: got %q want original-result", origResult.Content)
	}
	if out1[2].Content != blockS1C2 {
		t.Fatalf("sess-1 call-2 replay = %q, want %q", out1[2].Content, blockS1C2)
	}
	if out1[3].Content != "rejected-result" || out1[3].ToolResult.Content != "rejected-result" {
		t.Fatalf("rejected tool result was overwritten: (%q, %+v)", out1[3].Content, out1[3].ToolResult)
	}

	out2 := EnrichHistory("sess-2", history, stash)
	if out2[1].Content != blockS2C1 || out2[1].ToolResult == nil || out2[1].ToolResult.Content != blockS2C1 {
		t.Fatalf("sess-2 call-1 replay = (%q, %+v), want %q", out2[1].Content, out2[1].ToolResult, blockS2C1)
	}
	if out2[2].Content != "" {
		t.Fatalf("sess-2 call-2 leaked sess-1 block: %q", out2[2].Content)
	}
	if !strings.Contains(out2[1].Content, "SPEC_POSTURE_STUB_REQUIRED") {
		t.Fatalf("expected spec posture code in sess-2 replay, got %q", out2[1].Content)
	}
}
