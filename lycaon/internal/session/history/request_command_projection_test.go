package history

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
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
			Invocation:     &api.InvocationReceipt{ID: "receipt", ToolCallID: "call", Status: "completed", Invoked: new(true), SourceRevision: "source-revision"},
			CommandProgram: &api.CommandProgramReceipt{ID: "program", ParentReceiptID: "receipt", SourceRef: "output:program-source:program", State: "completed", StatusCode: &exit, SettledAt: &settled}}},
	}
}

func TestCompletedCommandProjectionPreservesFactsAndRecovery(t *testing.T) {
	rows := largeRecordedCommand()
	got := projectCompletedCommands(recordsReachCtx(t), rows)
	if len(got) != 2 || len(got[1].ToolCalls) != 0 || got[1].ToolResult != nil {
		t.Fatalf("exchange was not replaced atomically: %+v", got)
	}
	if !strings.Contains(got[1].Content, recordQuery) {
		t.Fatalf("positive witness names no record query: %s", got[1].Content)
	}
	for _, text := range []string{`"exit_code":1`, `"source_revision":"source-revision"`, `message_id = 'call-row'`, `"message_id":"result-row"`, `command#1`, `output:program-source:program`} {
		if !strings.Contains(got[1].Content, text) {
			t.Fatalf("missing %s: %s", text, got[1].Content)
		}
	}
	withoutRecords := projectCompletedCommands(t.Context(), rows)
	if len(withoutRecords) != 2 || strings.Contains(withoutRecords[1].Content, recordQuery) {
		t.Fatalf("negative witness names a query its reader cannot run: %s", withoutRecords[1].Content)
	}
	if !strings.Contains(withoutRecords[1].Content, "Original arguments and full output are omitted on this turn") {
		t.Fatalf("negative witness missing specific non-recall omission notice: %s", withoutRecords[1].Content)
	}
	if len(rows[1].ToolCalls[0].Args["command"].(string)) < 60000 || rows[2].ToolResult.CommandProgram == nil {
		t.Fatal("canonical exchange changed")
	}
	if got := projectCompletedCommands(t.Context(), rows, 100000); len(got) != 3 {
		t.Fatal("fitting exchange projected needlessly")
	}
	newest := largeRecordedCommand()[1:]
	newest[0].ID, newest[0].Ord = "next-call", 5
	newest[1].ID, newest[1].Ord = "next-output", 6
	newest[1].Content = strings.Repeat("output ", 500)
	newest[1].ToolResult.Content = newest[1].Content
	overflow := projectOlderToolBodies(recordsReachCtx(t), append(rows, newest...))
	if len(overflow) != 4 || overflow[1].ToolResult != nil || len(overflow[2].ToolCalls) != 1 ||
		overflow[3].ToolResult == nil || overflow[3].Content != newest[1].Content {
		t.Fatalf("overflow lost active exchange or retained superseded command: %d messages", len(overflow))
	}
	rows[2].ToolResult.CommandProgram.SettledAt = nil
	if got := projectCompletedCommands(t.Context(), rows); len(got) != 3 {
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
		if got := projectCompletedCommands(t.Context(), rows); len(got) != 3 {
			t.Fatal("unmatched exchange was projected")
		}
	}
}

func TestFittingLargeCompletedSourceLeavesRoomForContinuation(t *testing.T) {
	for tool, ctx := range map[string]context.Context{"command": recordsReachCtx(t), "recall": recallReachCtx(t)} {
		t.Run(tool, func(t *testing.T) {
			rows := largeRecordedCommand()
			sessionRepositories := storetest.New(t, testdbseed.DefaultProjectID)
			svc := &Service{sessionStore: sessionRepositories.Sessions, transcriptStore: sessionRepositories.Transcript, compactionStore: sessionRepositories.Compaction, recordsReadable: func(context.Context, *api.Session) bool { return true }}
			cfg := compaction.DefaultCompactionConfig()
			cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 8192, HardCeilingPct: 73})
			svc.Compactor = compaction.NewSimpleCompactor(cfg, nil)
			req := modelcall.CompletionRequest{
				Messages: append([]api.Message{{ID: "standing", Role: api.MessageRoleSystem, Content: strings.Repeat("standing ", 100)}}, rows...),
				Tools:    []tools.ToolMeta{stockToolMeta(t, tool)},
			}
			fitted, err := svc.FitRequest(ctx, &api.Session{ID: "s"}, rows, req, nil, nil)
			testutil.FailErr(t, "fit settled source", err)
			if modelcall.EstimateRequestInput(fitted) >= 6000 || !strings.Contains(fitted.Messages[len(fitted.Messages)-1].Content, `"exit_code":1`) {
				t.Fatalf("settled source still blocks continuation: %+v", fitted)
			}
			testutil.FailErr(t, "active instruction survives", validateRequestIntent(rows, fitted.Messages))
		})
	}
}
