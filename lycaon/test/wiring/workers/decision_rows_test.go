package workers

import (
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func questionInsert(question, options string) string {
	return "INSERT INTO decision_requests(question, options) VALUES ('" + question + "', " + options + ");"
}

func answerInsert(request, answer string) string {
	return "INSERT INTO decision_answers(request_id, answer) VALUES ('" + request + "', '" + answer + "');"
}

// writesRecords runs one statement in a turn of the coordinator's own and
// returns what the model reads of it.
func (f *workerFlow) writesRecords(sql string) string {
	f.t.Helper()
	return f.coordinatorCalls(runsOnRecords(sql))
}

// coordinatorCalls makes one call in a turn of the coordinator's own and returns
// what the model reads of it.
func (f *workerFlow) coordinatorCalls(call api.ToolCall) string {
	f.t.Helper()
	f.scripts.Push("coordinator", call)
	_, err := f.h.Sessions.Manager.Submissions.Prompt(f.ctx, f.sess.ID, "Go on")
	testutil.FailErr(f.t, "coordinator turn", err)
	messages, err := f.h.Store.Transcript.GetMessages(f.ctx, f.sess.ID)
	testutil.FailErr(f.t, "load transcript", err)
	for _, msg := range messages {
		if msg.ToolResult != nil && msg.ToolResult.ToolCallID == call.ID {
			return msg.ToolResult.Content
		}
	}
	f.t.Fatal("the coordinator's call has no result")
	return ""
}

// oldCall is a call to a removed tool as older chats made it, and the command
// with the statement that its refusal must offer.
func oldCall(t *testing.T, tool string, args map[string]any) (old, now api.ToolCall, statement string) {
	t.Helper()
	offered, ok := recordrelations.StatementForCall(tool, args, nil)
	if !ok || len(offered.Unplaced) > 0 {
		t.Fatalf("%s has no statement for its call: %+v", tool, offered)
	}
	return api.ToolCall{ID: uuid.NewString(), Name: tool, Args: args},
		commandCall(uuid.NewString(), recordrelations.SQLiteCommand(`"$db/records.db"`, offered.SQL)), offered.SQL
}

// asked returns the request that the worker's summary brought the coordinator.
func (f *workerFlow) asked(question string) api.WorkerDecisionRequest {
	f.t.Helper()
	messages, err := f.h.Store.Transcript.GetMessages(f.ctx, f.sess.ID)
	testutil.FailErr(f.t, "load transcript", err)
	for _, msg := range messages {
		if msg.WorkerSummary == nil {
			continue
		}
		env, ok := workercompletion.ParseWorkerCompletionEnvelope(msg.WorkerSummary.Envelope)
		if ok && env.DecisionRequest != nil && env.DecisionRequest.Question == question {
			if !strings.Contains(msg.Content, env.DecisionRequest.DecisionID) {
				f.t.Errorf("the message does not name the question's ID: %s", msg.Content)
			}
			return *env.DecisionRequest
		}
	}
	f.t.Fatalf("no summary brought %q", question)
	return api.WorkerDecisionRequest{}
}

// A question stops the worker where it stands: nothing after it in the command
// runs. Its answer goes to that one question, once, and the same round goes on
// with the text of the chosen option.
func TestAWorkersQuestionHoldsItsRoundUntilOneAnswer(t *testing.T) {
	f := newWorkerFlow(t, "asking-rows")
	const question = "Keep the old parser?"
	ask := commandCall(uuid.NewString(), `sqlite3 "$db/records.db" "`+questionInsert(question, `json_array('Keep it', 'Write a new one')`)+`"; echo late > late.txt`)
	f.scripts.Push("path-explorer", ask, reads("main.go"), delivers("complete", "Read main"))
	f.seed("main.go", "package main\n")
	f.start("parser", "path-explorer", "Read main")
	f.drain()

	asking := f.wantState("parser", api.WorkerStateAsking, workerstate.ReasonNone)
	results := f.toolResults("parser")
	if len(results) != 1 || results[0].TurnEffect == nil || results[0].TurnEffect.Kind != api.TurnEffectKindParks {
		t.Fatalf("the round made %d calls, the last with %+v", len(results), results[len(results)-1].TurnEffect)
	}
	if !strings.Contains(results[0].Content, policycode.CommandEndedWithTurn.String()) {
		t.Errorf("the result does not say what did not run: %s", results[0].Content)
	}
	request := f.asked(question)

	if got := f.writesRecords(answerInsert(uuid.NewString(), "2")); !strings.Contains(got, policycode.CommandPlanInvalid.String()) {
		t.Errorf("an answer to an unknown question: %s", got)
	}
	f.writesRecords(answerInsert(request.DecisionID, "2"))
	if got := f.writesRecords(answerInsert(request.DecisionID, "1")); !strings.Contains(got, policycode.DecisionNotFound.String()) {
		t.Errorf("a second answer: %s", got)
	}
	f.drain()
	done := f.wantState("parser", api.WorkerStateDelivered, workerstate.ReasonUnaccounted)
	if len(done.Rounds) != 1 || done.Rounds[0].JobID != asking.Rounds[0].JobID {
		t.Errorf("the answer started another round: %+v", done.Rounds)
	}

	task, _, err := f.h.Workers.Tasks.ReadTask(f.ctx, asking.Rounds[0].JobID)
	testutil.FailErr(t, "load the job", err)
	messages, err := f.h.Store.Transcript.GetMessages(f.ctx, task.ChildSessionID)
	testutil.FailErr(t, "load the worker's transcript", err)
	var answers []string
	for _, msg := range messages {
		if msg.Kind == api.MessageKindWorkerDecisionAnswer && msg.WorkflowFeedback != nil {
			answers = append(answers, msg.WorkflowFeedback.Answer)
		}
	}
	if !slices.Equal(answers, []string{"Write a new one"}) {
		t.Errorf("the worker was answered %q", answers)
	}
}

// A model that still calls the removed tools reads the statement that does the
// same, and the statement works as it is offered.
func TestCallsOfTheRemovedDecisionToolsLeadToTheirRows(t *testing.T) {
	f := newWorkerFlow(t, "removed-decision-tools")
	f.seed("main.go", "package main\n")
	const question = "The parser's old path is still imported. Keep it?"
	asks, asksNow, asksSQL := oldCall(t, "request_decision", map[string]any{"question": question, "options": []any{"Keep it", "Remove it; update the imports"}, "blocker_class": "decision"})
	f.scripts.Push("path-explorer", asks, asksNow, reads("main.go"), delivers("complete", "Looked at the parser"))
	f.start("parser", "path-explorer", "Look at the parser")
	f.drain()
	if results := f.toolResults("parser"); len(results) != 2 || !strings.Contains(results[0].Content, policycode.ToolNotOffered.String()) || !strings.Contains(results[0].Content, asksSQL) {
		t.Fatalf("the worker read %+v", results)
	}
	f.asked(question)

	answers, answersNow, answersSQL := oldCall(t, "answer_decision", map[string]any{"worker": "parser", "answer": "2"})
	if got := f.coordinatorCalls(answers); !strings.Contains(got, policycode.ToolNotOffered.String()) || !strings.Contains(got, answersSQL) {
		t.Errorf("the coordinator read %s", got)
	}
	f.wantState("parser", api.WorkerStateAsking, workerstate.ReasonNone)
	f.coordinatorCalls(answersNow)
	f.drain()
	f.wantState("parser", api.WorkerStateDelivered, workerstate.ReasonUnaccounted)
}

// Of a question and a result in one command neither counts, in either order and
// also in one commit, and the round goes on.
func TestAQuestionAndADeliveryInOneCommandAreBothRefused(t *testing.T) {
	f := newWorkerFlow(t, "question-and-delivery")
	f.seed("main.go", "package main\n")
	question, result := questionInsert("Go on?", "NULL"), deliveryInsert("partial", "Refused")
	for name, c := range map[string]struct{ sql, code string }{
		"question first": {question + result, policycode.RecordTurnEndRepeated.String()},
		"result first":   {result + question, policycode.RecordTurnEndRepeated.String()},
		"one commit":     {"BEGIN; " + question + result + " COMMIT;", policycode.RecordTurnEndNotAlone.String()},
	} {
		t.Run(name, func(t *testing.T) {
			f.t = t
			worker := strings.ReplaceAll(name, " ", "-")
			f.scripts.Push("path-explorer", reads("main.go"), runsOnRecords(c.sql), runsOnRecords(deliveryInsert("complete", "Accepted")))
			f.start(worker, "path-explorer", "Read main")
			f.drain()
			f.wantState(worker, api.WorkerStateDelivered, workerstate.ReasonUnaccounted)
			if got := f.settledReport(worker); got.CompletionReport == nil || got.CompletionReport.Brief != "Accepted" {
				t.Errorf("the round delivered %+v", got.CompletionReport)
			}
			if results := f.toolResults(worker); len(results) != 3 || !strings.Contains(results[1].Content, c.code) {
				t.Errorf("the round made %d calls, the refused one with %s", len(results), results[1].Content)
			}
			f.accountAny("result of " + worker + " read")
		})
	}
}

// A question that cannot be asked is refused with the column to correct, and the
// round goes on.
func TestARefusedQuestionLeavesTheRoundOpen(t *testing.T) {
	f := newWorkerFlow(t, "refused-question")
	f.seed("main.go", "package main\n")
	image := uuid.NewString()
	for name, c := range map[string]struct{ sql, code, names string }{
		"empty":         {questionInsert("  ", "NULL"), policycode.ToolArgsInvalid.String(), "question"},
		"one option":    {questionInsert("Which?", "json_array('Only')"), policycode.ToolArgsInvalid.String(), "options"},
		"unknown class": {"INSERT INTO decision_requests(question, blocker_class) VALUES ('Which?', 'mood');", policycode.ToolArgsInvalid.String(), "blocker_class"},
		"no image":      {"INSERT INTO decision_requests(question, artifacts) VALUES ('Which?', json_array('" + image + "'));", policycode.RequestDecisionArtifactNotFound.String(), ""},
		"no image ID":   {"INSERT INTO decision_requests(question, artifacts) VALUES ('Which?', json_array('first.png'));", policycode.RequestDecisionArtifactShape.String(), "artifacts"},
		"two questions": {questionInsert("First?", "NULL") + questionInsert("Second?", "NULL"), policycode.RecordTurnEndRepeated.String(), ""},
	} {
		t.Run(name, func(t *testing.T) {
			f.t = t
			worker := strings.ReplaceAll(strings.ToLower(name), " ", "-")
			f.scripts.Push("path-explorer", reads("main.go"), runsOnRecords(c.sql), runsOnRecords(deliveryInsert("complete", "Went on")))
			f.start(worker, "path-explorer", "Read main")
			f.drain()
			f.wantState(worker, api.WorkerStateDelivered, workerstate.ReasonUnaccounted)
			results := f.toolResults(worker)
			if got := results[1].Content; !strings.Contains(got, c.code) || !strings.Contains(got, c.names) {
				t.Errorf("the refusal is %s", got)
			}
			f.accountAny("result of " + worker + " read")
		})
	}
}
