package history

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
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
		{ID: "ask", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "call-ask", Name: "command", Args: map[string]any{"command": `sqlite3 "$db/records.db" "INSERT INTO decision_requests(question, options) VALUES ('Strict or lenient?', json_array('strict', 'lenient'))"`}}}},
		{ID: "ask-result", Role: api.MessageRoleTool, Content: "1 row inserted into decision_requests",
			ToolResult: &api.ToolResult{Tool: "command", ToolCallID: "call-ask", AssistantMessageID: "ask", Content: "1 row inserted into decision_requests", Outcome: api.ToolResultOutcomeCompleted}},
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
	assertIdenticalWire := func(t *testing.T, workerChild bool) {
		t.Helper()
		render := func(t *testing.T, typed bool) []string {
			t.Helper()
			cfg := compaction.DefaultCompactionConfig()
			svc, sqlStore, sess := stableTurnSession(t, cfg)
			if workerChild {
				child, err := sqlStore.Sessions.CreateChild(t.Context(), sess, api.SpawnChildRequest{
					AgentType: "implementer",
				})
				testutil.FailErr(t, "create worker child session", err)
				if !child.IsWorkerChild() {
					t.Fatalf("expected worker child session, got parent=%q", child.ParentSessionID)
				}
				sess = child
			}
			testutil.FailErr(t, "append worker rows", sqlStore.Transcript.AppendMessages(t.Context(), sess.ID, workerCoordinatorTranscript(typed)...))
			if typed {
				persisted, err := sqlStore.Transcript.GetMessages(t.Context(), sess.ID)
				testutil.FailErr(t, "read persisted worker rows", err)
				if len(persisted) != 7 {
					t.Fatalf("persisted rows = %d, want 7", len(persisted))
				}
				if persisted[0].Kind != api.MessageKindWorkerAssignment || persisted[5].Kind != api.MessageKindWorkerAssignment {
					t.Fatalf("persisted assignment kinds = (%q, %q), want %q", persisted[0].Kind, persisted[5].Kind, api.MessageKindWorkerAssignment)
				}
				if persisted[3].Kind != api.MessageKindWorkerDecisionAnswer || persisted[3].WorkflowFeedback == nil ||
					persisted[3].WorkflowFeedback.Answer != "strict" || persisted[3].WorkflowFeedback.ResolvedBy != "coordinator" {
					t.Fatalf("persisted decision answer metadata lost: kind=%q feedback=%+v", persisted[3].Kind, persisted[3].WorkflowFeedback)
				}
			}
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
		joined := strings.Join(typed, "\n")
		for _, want := range []string{"Goal: tidy the parser", "Coordinator decision: strict", "Also cover the lexer"} {
			if !strings.Contains(joined, want) {
				t.Fatalf("rendered worker wire request dropped retained content %q:\n%s", want, joined)
			}
		}
	}

	t.Run("worker_child_session", func(t *testing.T) { assertIdenticalWire(t, true) })
	t.Run("root_session_control", func(t *testing.T) { assertIdenticalWire(t, false) })
}

// A call without a result is left out of the request. The answer to a worker
// still says what was asked.
func TestWorkerAnswerNamesItsQuestionWithAndWithoutTheCall(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	const question = "Strict or lenient?"
	for _, answered := range []bool{true, false} {
		cfg := compaction.DefaultCompactionConfig()
		svc, sqlStore, sess := stableTurnSession(t, cfg)
		child, err := sqlStore.Sessions.CreateChild(t.Context(), sess, api.SpawnChildRequest{AgentType: "implementer"})
		testutil.FailErr(t, "create worker child session", err)
		rows := workerCoordinatorTranscript(true)
		rows[3].Content, err = guidance.RenderGuidance(t.Context(), "utility/worker-decision-answer", map[string]any{"question": question, "answer": "strict", "user": false})
		testutil.FailErr(t, "render the answer", err)
		if !answered {
			rows = slices.Delete(rows, 2, 3)
		}
		testutil.FailErr(t, "append worker rows", sqlStore.Transcript.AppendMessages(t.Context(), child.ID, rows...))
		request := wireRequest{svc: svc, sess: child, frame: "Standing instructions.", budgets: fixedBudgets{window: cfg.ModelContextWindow},
			provider: openaicompat.New("fixture", "http://127.0.0.1:1", "fixture", []modelinfo.Entry{{ID: "fixture-model"}}).WithProfile(providerprofile.Fireworks())}
		_, wire := request.render(t)
		joined := strings.Join(wire, "\n")
		if strings.Contains(joined, "call-ask") != answered {
			t.Fatalf("result stored = %t, but the request is:\n%s", answered, joined)
		}
		// The call names the question too.
		want := 1
		if answered {
			want = 2
		}
		if strings.Count(joined, question) != want {
			t.Fatalf("result stored = %t: the answer does not name its question:\n%s", answered, joined)
		}
	}
}
