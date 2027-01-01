package compaction

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestContinuationRetainsFailedExecutionWithoutSummary(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	code := 1
	result := &api.ToolResult{Tool: "command", ToolCallID: "call", ToolArgs: map[string]any{"command": "make build | verify"}, Outcome: api.ToolResultOutcomeCompleted,
		Invocation:     &api.InvocationReceipt{ID: "receipt", ToolCallID: "call", Invoked: new(true), Status: "completed", SourceRevision: "revision", SourceVerdict: "failed"},
		CommandProgram: &api.CommandProgramReceipt{ID: "program", ParentReceiptID: "receipt", State: "completed", StatusCode: &code, Activities: []api.CommandActivity{{CompletedEffects: 2, UncertainEffects: 1, JobHandle: "job"}}},
		Process:        &api.ToolProcessHandle{Handle: "process"}}
	row := ContextMessageFromAPI(api.Message{ID: "result", Ord: 5, Role: api.MessageRoleTool, Content: "failed build", ToolResult: result})
	sources, _, err := prepareContinuationSources([]ContextMessage{row})
	testutil.FailErr(t, "project execution", err)
	if len(sources) != 1 || sources[0].Execution == nil || sources[0].Execution.ExitCode == nil || *sources[0].Execution.ExitCode != 1 {
		t.Fatalf("execution lost: %+v", sources)
	}
	record := &messageview.Continuation{Format: messageview.ContinuationFormat, Window: 32768, ThroughOrd: 5, Sources: sources}
	clone := messageview.CloneContinuation(record)
	*clone.Sources[0].Execution.ExitCode = 0
	clone.Sources[0].Execution.Effects.Completed = 0
	clone.Sources[0].Execution.BackgroundHandles[0] = "changed"
	if *record.Sources[0].Execution.ExitCode != 1 || record.Sources[0].Execution.Effects.Completed != 2 || record.Sources[0].Execution.BackgroundHandles[0] != "job" {
		t.Fatal("cloning changed recorded exit")
	}
	rendered, err := RenderContinuation(t.Context(), record, 0)
	testutil.FailErr(t, "render execution without prose", err)
	detail := recoverySources(record.Sources, 16)[0].templateVars()
	if detail["exit_code"] != "1" || detail["verdict"] != "failed" || detail["message_id"] != "result" {
		t.Fatalf("recorded outcome = %+v", detail)
	}
	if rendered == "" || strings.Contains(rendered, `"receipt_id":"receipt"`) {
		t.Fatal("continuation rendered internal receipt JSON")
	}
}

func TestOnlyAStatedCheckCarriesAVerdict(t *testing.T) {
	for command, want := range map[string]string{
		"curl -s http://localhost:3000": "",
		"go test ./... | verify":        "passed",
	} {
		exec := ContextMessageFromAPI(api.Message{ID: "result", Role: api.MessageRoleTool, Content: "done", ToolResult: &api.ToolResult{
			Tool: "command", ToolCallID: "call", ToolArgs: map[string]any{"command": command},
			Invocation: &api.InvocationReceipt{ID: "receipt", Tool: "command", ToolCallID: "call", Invoked: new(true), Status: "completed", SourceVerdict: "passed"},
		}}).Execution
		if exec == nil || exec.SourceVerdict != want {
			t.Errorf("%s: recorded execution = %+v, want verdict %q", command, exec, want)
		}
	}
}

func TestSummaryPartsKeepIdentityAndHandles(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	row := ContextMessage{ID: "write-message", Ord: 4, Role: "assistant", ToolCalls: []api.ToolCall{{ID: "call", Name: "command", Args: map[string]any{"command": strings.Repeat("source", 200)}}}, EvidenceHandles: []string{"command#1"}}
	_, prepared, err := prepareContinuationSources([]ContextMessage{row})
	testutil.FailErr(t, "prepare source", err)
	page, err := buildCompactionPage(t.Context(), SessionInfo{}, prepared, summaryPageCursor{partNumber: 1}, 1024, 32)
	testutil.FailErr(t, "build compaction page", err)
	if len(page.Parts) < 2 {
		t.Fatal("fixture did not split")
	}
	for i, part := range page.Parts {
		if part.MessageID != "write-message" || part.Ord != 4 || part.Part != i+1 {
			t.Fatalf("part %d lost identity: %+v", i, part)
		}
		if part.HandlesText != "command#1" {
			t.Fatalf("part %d lost handles: %+v", i, part)
		}
	}
	if !strings.Contains(page.Text, "command#1") || strings.Contains(page.Text, "interface {} Value") {
		t.Fatalf("unusable handles: %s", page.Text)
	}
}
