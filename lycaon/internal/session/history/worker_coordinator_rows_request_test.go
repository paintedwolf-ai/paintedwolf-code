package history

import (
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// workerCoordinatorTranscript is a worker round as its child session holds it:
// the brief, a decision request and its answer, an instruction, and the work
// between them. typed adds the kinds, and the answer's question, that the host
// writes on the coordinator's rows.
func workerCoordinatorTranscript(typed bool) []api.Message {
	at := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	rows := []api.Message{
		{ID: "brief", Role: api.MessageRoleUser, Content: "Host guidance for the round.\n\nGoal: tidy the parser\n\nDone when:\n- tests pass"},
		{ID: "ask", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "call-ask", Name: "request_decision", Args: map[string]any{"question": "Strict or lenient?", "options": []any{"strict", "lenient"}}}}},
		{ID: "ask-result", Role: api.MessageRoleTool, Content: `{"status":"decision_requested"}`,
			ToolResult: &api.ToolResult{Tool: "request_decision", ToolCallID: "call-ask", AssistantMessageID: "ask", Content: `{"status":"decision_requested"}`, Outcome: api.ToolResultOutcomeCompleted}},
		{ID: "answer", Role: api.MessageRoleUser, Content: "Coordinator decision: strict\nContinue the task with this choice."},
		{ID: "work", Role: api.MessageRoleAssistant, Content: "Parser tightened."},
		{ID: "instruction", Role: api.MessageRoleUser, Content: "Host guidance for the round.\n\nAlso cover the lexer"},
		{ID: "more", Role: api.MessageRoleAssistant, Content: "Lexer covered."},
	}
	for i := range rows {
		rows[i].CreatedAt = at.Add(time.Duration(i) * time.Second)
	}
	if typed {
		rows[0].Kind = api.MessageKindWorkerAssignment
		rows[3].Kind, rows[3].WorkflowFeedback = api.MessageKindWorkerDecisionAnswer, &api.WorkflowFeedbackMeta{
			Prompt: "Strict or lenient?", ResponseType: api.FeedbackResponseSingleChoice, Options: []string{"strict", "lenient"},
			AllowOther: true, Answer: "strict", ResolvedBy: "coordinator"}
		rows[5].Kind = api.MessageKindWorkerAssignment
	}
	return rows
}

// The kinds and answer feedback on a worker's coordinator rows are presentation
// facts: the worker's model request through load, assembly, fitting, and
// provider serialization is byte-identical with and without them.
func TestTypedCoordinatorRowsLeaveTheWorkerRequestUnchanged(t *testing.T) {
	render := func(t *testing.T, typed bool) []string {
		t.Helper()
		cfg := compaction.DefaultCompactionConfig()
		svc, sqlStore, sess := stableTurnSession(t, cfg)
		testutil.FailErr(t, "append worker rows", sqlStore.Transcript.AppendMessages(t.Context(), sess.ID, workerCoordinatorTranscript(typed)...))
		request := wireRequest{svc: svc, sess: sess, frame: "Standing instructions.", budgets: fixedBudgets{window: cfg.ModelContextWindow},
			provider: openaicompat.New("fixture", "http://127.0.0.1:1", "fixture", []modelinfo.Entry{{ID: "fixture-model"}}).WithProfile(providerprofile.Fireworks())}
		_, wire := request.render(t)
		return wire
	}
	untyped, typed := render(t, false), render(t, true)
	// Every transcript row reaches the request alongside the standing frame.
	if len(untyped) <= len(workerCoordinatorTranscript(false)) {
		t.Fatalf("untyped request has %d messages", len(untyped))
	}
	if len(typed) != len(untyped) {
		t.Fatalf("typed rows changed the worker request from %d to %d messages", len(untyped), len(typed))
	}
	for i := range typed {
		if typed[i] != untyped[i] {
			t.Fatalf("typed rows changed request message %d:\ntyped   %s\nuntyped %s", i, typed[i], untyped[i])
		}
	}
}
