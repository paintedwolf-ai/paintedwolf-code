package history

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/recall/recallargs"
	"github.com/lycaon/lycaon/internal/session/limits/limitstest"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func largeRecordedCommand() []api.Message {
	settled, exit := time.Now(), 1
	return []api.Message{
		{ID: "request", Ord: 2, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Build and verify the game"},
		{ID: "call-row", Ord: 3, Seq: 3, Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "call", Name: "command", Args: map[string]any{"command": strings.Repeat("large source ", 6000)}}}},
		{ID: "result-row", Ord: 4, Seq: 4, Role: api.MessageRoleTool, EvidenceHandles: []string{"command#1"}, ToolResult: &api.ToolResult{Tool: "command", ToolCallID: "call", Outcome: api.ToolResultOutcomeCompleted,
			Invocation:     &api.InvocationReceipt{ID: "receipt", ToolCallID: "call", Status: "completed", Invoked: true, SourceRevision: "source-revision"},
			CommandProgram: &api.CommandProgramReceipt{ID: "program", ParentReceiptID: "receipt", SourceRef: "output:program-source:program", State: "completed", StatusCode: &exit, SettledAt: &settled}}},
	}
}

func TestCompletedCommandProjectionPreservesFactsAndRecovery(t *testing.T) {
	rows := largeRecordedCommand()
	got := projectCompletedCommands(recallReachCtx(t), true, rows)
	if len(got) != 2 || len(got[1].ToolCalls) != 0 || got[1].ToolResult != nil {
		t.Fatalf("exchange was not replaced atomically: %+v", got)
	}
	if !strings.Contains(got[1].Content, "recall(history.") {
		t.Fatalf("positive witness missing recall(history...) when recallAvailable=true: %s", got[1].Content)
	}
	callRow := rows[1]
	callRecall := recallargs.HistoryCall(recallargs.HistoryRequest{ThroughOrd: callRow.Ord, MessageID: callRow.ID, SourceSeq: callRow.Seq, Format: "text", BodyRunes: 4096}).String()
	for _, text := range []string{`"exit_code":1`, `"source_revision":"source-revision"`, callRecall, `"message_id":"result-row"`, `command#1`, `output:program-source:program`} {
		if !strings.Contains(got[1].Content, text) {
			t.Fatalf("missing %s: %s", text, got[1].Content)
		}
	}
	withoutRecall := projectCompletedCommands(t.Context(), false, rows)
	if len(withoutRecall) != 2 || strings.Contains(withoutRecall[1].Content, "recall(history.") {
		t.Fatalf("negative witness leaked recall(history...) when recallAvailable=false: %s", withoutRecall[1].Content)
	}
	if !strings.Contains(withoutRecall[1].Content, "Original arguments and full output are omitted on this turn") {
		t.Fatalf("negative witness missing specific non-recall omission notice: %s", withoutRecall[1].Content)
	}
	if len(rows[1].ToolCalls[0].Args["command"].(string)) < 60000 || rows[2].ToolResult.CommandProgram == nil {
		t.Fatal("canonical exchange changed")
	}
	if got := projectCompletedCommands(t.Context(), true, rows, 100000); len(got) != 3 {
		t.Fatal("fitting exchange projected needlessly")
	}
	newest := largeRecordedCommand()[1:]
	newest[0].ID, newest[0].Ord = "next-call", 5
	newest[1].ID, newest[1].Ord = "next-output", 6
	newest[1].Content = strings.Repeat("output ", 500)
	newest[1].ToolResult.Content = newest[1].Content
	overflow := projectOlderToolBodies(recallReachCtx(t), true, append(rows, newest...))
	if len(overflow) != 4 || overflow[1].ToolResult != nil || len(overflow[2].ToolCalls) != 1 ||
		overflow[3].ToolResult == nil || overflow[3].Content != newest[1].Content {
		t.Fatalf("overflow lost active exchange or retained superseded command: %d messages", len(overflow))
	}
	rows[2].ToolResult.CommandProgram.SettledAt = nil
	if got := projectCompletedCommands(t.Context(), true, rows); len(got) != 3 {
		t.Fatal("live program was projected as settled")
	}
}

func TestCommandProjectionRequiresCompleteMatchingReceipts(t *testing.T) {
	for _, mutate := range []func([]api.Message){
		func(r []api.Message) { r[2].ToolResult.Invocation.ToolCallID = "different" },
		func(r []api.Message) { r[2].ToolResult.CommandProgram.ParentReceiptID = "different" },
		func(r []api.Message) { r[2].ToolResult.ToolCallID = "different" },
		func(r []api.Message) {
			r[1].ToolCalls = append(r[1].ToolCalls, api.ToolCall{ID: "outstanding", Name: "command"})
		},
		func(r []api.Message) { r[1].ToolCalls[0].Name = "other" },
	} {
		rows := largeRecordedCommand()
		mutate(rows)
		if got := projectCompletedCommands(t.Context(), true, rows); len(got) != 3 {
			t.Fatal("unmatched exchange was projected")
		}
	}
}

func TestFittingLargeCompletedSourceLeavesRoomForContinuation(t *testing.T) {
	rows := largeRecordedCommand()
	sessionRepositories := storetest.New(t, testdbseed.DefaultProjectID)
	svc := &Service{sessionStore: sessionRepositories.Sessions, transcriptStore: sessionRepositories.Transcript, compactionStore: sessionRepositories.Compaction, recallAvailable: func(context.Context, *api.Session) bool { return true }}
	cfg := compaction.DefaultCompactionConfig()
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 8192, HardCeilingPct: 73})
	svc.Compactor = compaction.NewSimpleCompactor(cfg, nil)
	req := modelcall.CompletionRequest{
		Messages: append([]api.Message{{ID: "standing", Role: api.MessageRoleSystem, Content: strings.Repeat("standing ", 100)}}, rows...),
		Tools:    []tools.ToolMeta{recallToolMeta(t)},
	}
	fitted, err := svc.FitRequest(t.Context(), &api.Session{ID: "s"}, rows, req, nil, nil)
	testutil.FailErr(t, "fit settled source", err)
	if modelcall.EstimateRequestInput(fitted) >= 6000 || !strings.Contains(fitted.Messages[len(fitted.Messages)-1].Content, `"exit_code":1`) {
		t.Fatalf("settled source still blocks continuation: %+v", fitted)
	}
	testutil.FailErr(t, "active instruction survives", validateRequestIntent(rows, fitted.Messages))
}
