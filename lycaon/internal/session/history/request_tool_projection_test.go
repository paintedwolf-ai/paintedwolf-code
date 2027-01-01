package history

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestRecordedToolReferenceNamesRecoveryInvocation(t *testing.T) {
	body := strings.Repeat("Recorded observation. ", 1000)
	row := api.Message{ID: "original", Ord: 7, Seq: 12, Role: api.MessageRoleTool,
		Content: body, EvidenceHandles: []string{"read#1"},
		ToolResult: &api.ToolResult{Tool: "read", Content: body, Outcome: api.ToolResultOutcomeCompleted}}
	projected := projectRecordedToolBodies(recordsReachCtx(t), []api.Message{row})[0]
	if !strings.Contains(projected.Content, recordQuery) || !strings.Contains(projected.Content, "message_id = 'original'") || !strings.Contains(projected.Content, "read#1") {
		t.Fatalf("compacted observation does not name its own record: %s", projected.Content)
	}
	if len(projected.Content) > 2048 || row.Content != body || row.ToolResult.Content != body {
		t.Fatal("recovery cue exceeded its projection budget or changed the original observation")
	}

	withoutRecords := projectRecordedToolBodies(t.Context(), []api.Message{row})[0]
	if strings.Contains(withoutRecords.Content, recordQuery) {
		t.Fatalf("negative witness names a query its reader cannot run: %s", withoutRecords.Content)
	}
	if !strings.Contains(withoutRecords.Content, "read#1") || !strings.Contains(withoutRecords.Content, "reacquire needed details") {
		t.Fatalf("negative witness lost handle or specific non-recall notice: %s", withoutRecords.Content)
	}
}

func TestStructuredToolProjectionKeepsItsRecoveryCue(t *testing.T) {
	raw, err := json.Marshal(map[string]any{"items": []any{strings.Repeat("observation ", 3000)}})
	testutil.FailErr(t, "encode structured observation", err)
	row := api.Message{ID: "original", Ord: 7, Role: api.MessageRoleTool, Content: string(raw),
		ToolResult: &api.ToolResult{Tool: "inspect", Content: string(raw), Outcome: api.ToolResultOutcomeCompleted}}
	content := projectRecordedToolBodies(recordsReachCtx(t), []api.Message{row})[0].Content
	if len(content) > 2048 || !strings.Contains(content, recordQuery) || !strings.Contains(content, `"wire_compacted":true`) {
		t.Fatalf("structured projection lost its cue, residue, or byte bound: %q", content)
	}
}

// An earlier command result shortened for the request says what it still shows.
func TestShortenedCommandResultStatesWhatItShows(t *testing.T) {
	stdout := strings.Repeat("one line of output\n", 1000)
	raw, err := json.Marshal(map[string]any{"program_id": "program", "state": "completed", "status": 0, "stdout": stdout, "stderr": "",
		"outputs": []api.CommandProgramOutputWindow{{Stream: "stdout", OutputPath: "$output/program.stdout", TotalBytes: int64(len(stdout)), TotalLines: 1000, Complete: true, InlineBudgetBytes: 65536}}})
	testutil.FailErr(t, "encode command result", err)
	row := api.Message{ID: "original", Ord: 7, Role: api.MessageRoleTool, Content: string(raw),
		ToolResult: &api.ToolResult{Tool: "command", Content: string(raw), Outcome: api.ToolResultOutcomeCompleted}}
	content := projectRecordedToolBodies(recordsReachCtx(t), []api.Message{row})[0].Content
	_, body, found := strings.Cut(content, "\n{")
	var shown struct {
		Stdout  string
		Outputs []api.CommandProgramOutputWindow
	}
	if !found {
		t.Fatalf("no result in %q", content)
	}
	testutil.FailErr(t, "decode shortened result", json.Unmarshal([]byte("{"+body), &shown))
	if len(shown.Outputs) != 1 {
		t.Fatalf("windows %+v", shown.Outputs)
	}
	window := shown.Outputs[0]
	head, tail, cut := strings.Cut(shown.Stdout, "…")
	if !cut || !window.Truncated || window.HeadEndByte != int64(len(head)) || stdout[window.TailStartByte:] != strings.TrimPrefix(tail, "\n") ||
		window.OmittedBytes != window.TailStartByte-window.HeadEndByte || window.OmittedLines == 0 {
		t.Fatalf("window %+v does not describe %q", window, shown.Stdout)
	}
}

func TestSmallObservationSurvivesModelFormattingOverhead(t *testing.T) {
	raw, err := json.Marshal(map[string]any{"content": "   731: checksum=original-cypress-7826", "offset": 731, "end_line": 731, "mode": "content", "receipt": map[string]any{"tool": "read"}})
	testutil.FailErr(t, "encode small observed row", err)
	content := "[read#1]\n" + string(raw) + "\n>>> Tool feedback\n" + strings.Repeat("recorded feedback\n", 105)
	original := api.Message{ID: "small-read", Ord: 3, Role: api.MessageRoleTool, Origin: api.MessageOriginTool, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierUntrusted, Content: content, EvidenceHandles: []string{"read#1"}, ToolResult: &api.ToolResult{Tool: "read", Content: content, Outcome: api.ToolResultOutcomeCompleted}}
	projected := transcript.Project([]api.Message{original})
	var row api.Message
	for _, m := range projected {
		if m.ID == original.ID {
			row = m
		}
	}
	if len(content) > 2048 || len(row.Content) <= 2048 {
		t.Fatalf("fixture missed the representation boundary: canonical=%d projected=%d", len(content), len(row.Content))
	}
	result := projectRecordedToolBodies(t.Context(), []api.Message{row})[0]
	if result.Content != content || !strings.Contains(result.Content, "checksum=original-cypress-7826") {
		t.Fatal("formatting overhead displaced a fitting observation")
	}
	if original.Content != content || original.ToolResult.Content != content {
		t.Fatal("projection changed canonical observation bytes")
	}
}

func TestFitRequestRetainsActiveTurnToolExchangesAcrossPriorTurns(t *testing.T) {
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{ProviderID: "fixture", Model: "small"}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	priorUser := strings.Repeat("Prior turn context. ", 250)
	priorTool := strings.Repeat("Prior turn observation. ", 400)
	activeRead := strings.Repeat("Active observation row. ", 90)
	reasoning := &api.ModelReasoning{ProviderID: "fixture", Model: "small", Text: "Checking prior and current observations"}
	testutil.FailErr(t, "append multi-turn history", sessionStore.Transcript.AppendMessages(t.Context(), sess.ID,
		api.Message{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: priorUser},
		api.Message{ID: "a1", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "c1", Name: "read"}}},
		api.Message{ID: "t1", Role: api.MessageRoleTool, Content: priorTool, ToolResult: &api.ToolResult{Tool: "read", ToolCallID: "c1", AssistantMessageID: "a1", Content: priorTool}},
		api.Message{ID: "u2", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: priorUser},
		api.Message{ID: "a2", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "c2", Name: "read"}}},
		api.Message{ID: "t2", Role: api.MessageRoleTool, Content: priorTool, ToolResult: &api.ToolResult{Tool: "read", ToolCallID: "c2", AssistantMessageID: "a2", Content: priorTool}},
		api.Message{ID: "current", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Compare original and current checksums"},
		api.Message{ID: "call-1", Role: api.MessageRoleAssistant, ModelReasoning: reasoning, ToolCalls: []api.ToolCall{{ID: "rc-1", Name: "recall"}}},
		api.Message{ID: "result-1", Role: api.MessageRoleTool, Content: activeRead, ToolResult: &api.ToolResult{Tool: "recall", ToolCallID: "rc-1", AssistantMessageID: "call-1", Content: activeRead}},
		api.Message{ID: "call-2", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "rd-2", Name: "read"}}},
		api.Message{ID: "result-2", Role: api.MessageRoleTool, Content: activeRead, ToolResult: &api.ToolResult{Tool: "read", ToolCallID: "rd-2", AssistantMessageID: "call-2", Content: activeRead}}))
	rows, err := sessionStore.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "load session rows", err)
	cfg := compaction.DefaultCompactionConfig()
	cfg.KeepRecentMessages = 16
	service := &Service{sessionStore: sessionStore.Sessions, transcriptStore: sessionStore.Transcript, compactionStore: sessionStore.Compaction, Compactor: compaction.NewSimpleCompactor(cfg, nil), recordsReadable: func(context.Context, *api.Session) bool { return true }}
	standing := api.Message{ID: "standing", Role: api.MessageRoleSystem, ContextPinned: true, Content: strings.Repeat("Standing instructions. ", 700)}
	budgets := catalogRequestBudgets{modelcall.NewCatalog("fixture", []modelinfo.Entry{{ID: "small", ContextLength: 8192}})}
	fitted, err := service.FitRequest(t.Context(), sess, rows, modelcall.CompletionRequest{Model: "small", Messages: append([]api.Message{standing}, rows...)}, budgets, nil)
	testutil.FailErr(t, "fit multi-exchange active turn", err)
	seen := map[string]api.Message{}
	for _, row := range fitted.Messages {
		seen[row.ID] = row
	}
	if _, ok := seen["t1"]; ok {
		t.Fatal("prior turn tool output was retained ahead of active turn exchanges")
	}
	if seen["result-1"].Content != activeRead || seen["result-2"].Content != activeRead || !reflect.DeepEqual(seen["call-1"].ModelReasoning, reasoning) {
		t.Fatal("active turn tool exchanges or model reasoning were not preserved intact")
	}
	if got := retainedToolTailMessages(rows, 1); got != 2 {
		t.Fatalf("heaviest load tail retention = %d, want 2", got)
	}
}
