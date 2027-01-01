package commands

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/scaffoldvars"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	wire "github.com/lycaon/lycaon/pkg/api"
)

const asksWhich = "INSERT INTO user_questions(question, response_type, options) VALUES ('Which platform?', 'single_choice', json_array('macOS', 'iOS'))"

// openQuestion is the question that the chat shows the person, or nil.
func (s *commandProgramSession) openQuestion(t *testing.T) (*wire.WorkflowRun, *wire.PendingFeedback) {
	t.Helper()
	run, err := s.h.Workflows.Manager.Store.Runs.ActiveBySession(t.Context(), s.session)
	testutil.FailErr(t, "load the active run", err)
	if run == nil {
		return nil, nil
	}
	ui, err := s.h.Workflows.Manager.Presentation.ComputeRunUI(t.Context(), run)
	testutil.FailErr(t, "read the question", err)
	return run, ui.PendingFeedback
}

// said are the texts of the person's answers that the transcript has for the model.
func (s *commandProgramSession) said(t *testing.T) []string {
	t.Helper()
	messages, err := s.h.Store.Transcript.GetMessages(t.Context(), s.session)
	testutil.FailErr(t, "read transcript", err)
	var out []string
	for _, msg := range messages {
		if msg.Kind == wire.MessageKindPersonDecision {
			out = append(out, msg.Content)
		}
	}
	return out
}

// A question to the person ends what its command does and parks the turn. The
// chat shows it with its options, nothing of the program after it has an effect
// on the records, and its answer is taken once.
func TestAQuestionToThePersonParksTheTurn(t *testing.T) {
	p := newProgramHost(t)
	python := "python - <<'PY'\nimport os, sqlite3\ndb = sqlite3.connect(os.environ['db'] + '/records.db')\ndb.execute(\"" + asksWhich + "\")\ndb.commit()\ndb.execute(\"INSERT INTO plan(label) VALUES ('late')\")\ndb.commit()\nPY"
	for name, program := range map[string]string{
		"shell":  recordsProgram(asksWhich) + "; echo late > late.txt; " + recordsProgram("INSERT INTO plan(label) VALUES ('late')"),
		"python": python,
	} {
		t.Run(name, func(t *testing.T) {
			s := p.startsWorkers(t, program, wire.CreateSessionRequest{}, "")
			testutil.FailErr(t, "prompt", s.prompt(t.Context()))

			run, question := s.openQuestion(t)
			if question == nil || question.Prompt != "Which platform?" || !slices.Equal(question.Options, []string{"macOS", "iOS"}) {
				t.Fatalf("the chat shows %+v: %s", question, s.toolText(t))
			}
			if got := s.toolText(t); !strings.Contains(got, policycode.RecordAfterTurnEnd.String()) {
				t.Errorf("the result does not say what did not run: %s", got)
			}
			if got := s.plan(t); slices.ContainsFunc(got, func(row string) bool { return strings.Contains(row, "late") }) {
				t.Errorf("the plan was changed after the question: %v", got)
			}
			if _, err := os.Stat(filepath.Join(s.dir, "late.txt")); !os.IsNotExist(err) {
				t.Errorf("a statement ran after the question: %v", err)
			}
			testutil.FailErr(t, "recover", s.h.Sessions.Records.RecoverAll(t.Context()))
			if _, again := s.openQuestion(t); again == nil || again.PhaseID != question.PhaseID {
				t.Errorf("recovery changed the question to %+v", again)
			}

			owner := s.h.OwnerCtx(t, t.Context())
			_, err := s.h.Workflows.Manager.Feedback.ResolveUserDecision(owner, s.session, run.ID, question.PhaseID, []string{"iOS"}, "")
			testutil.FailErr(t, "answer", err)
			vars, err := s.h.Workflows.Manager.Store.Runs.GetScaffoldVars(t.Context(), run.ID)
			testutil.FailErr(t, "read the run", err)
			if scaffoldvars.HasPendingUserInput(vars) {
				t.Error("the answered question still waits")
			}
			if _, err := s.h.Workflows.Manager.Feedback.ResolveUserDecision(owner, s.session, run.ID, question.PhaseID, []string{"macOS"}, ""); err == nil {
				t.Error("the question was answered twice")
			}
		})
	}
}

// The agent reads the answer with the question in the same turn's next request.
func TestTheAnswerToAQuestionReachesTheAgentOnce(t *testing.T) {
	p := newProgramHost(t)
	s := p.startsWorkers(t, recordsProgram(asksWhich), wire.CreateSessionRequest{}, "")
	testutil.FailErr(t, "prompt", s.prompt(t.Context()))
	run, question := s.openQuestion(t)
	if question == nil {
		t.Fatalf("no question waits: %s", s.toolText(t))
	}
	doJSON[json.RawMessage](t, s.h, http.MethodPost, "/v1/workflow-runs/"+run.ID+"/decisions/"+question.PhaseID,
		wire.ResolveWorkflowDecisionRequest{Choices: []string{"iOS"}, ExpectedRevision: run.Revision}, http.StatusOK)
	testutil.WaitFor(t, "the answer in the transcript", func() bool { return len(s.said(t)) > 0 })
	if got := s.said(t); len(got) != 1 || !strings.Contains(got[0], "iOS") {
		t.Errorf("the agent reads %q", got)
	}
}

// A model that still calls the removed tool reads the statement that asks the
// same question, and the chat shows it as it was meant.
func TestACallOfTheRemovedQuestionToolLeadsToItsRow(t *testing.T) {
	p := newProgramHost(t)
	s := p.startsWorkers(t, "pwd", wire.CreateSessionRequest{}, "")
	prompt := "Which of these should the page's first section show?\nIt can't show more than one."
	options := []string{"Opening hours", "The team's photos", "Prices & offers", "A map"}
	args := map[string]any{"prompt": prompt, "response_type": "single_choice", "options": []any{options[0], options[1], options[2], options[3]}}
	offered, ok := recordrelations.StatementForCall("ask_user", args, nil)
	if !ok || len(offered.Unplaced) > 0 {
		t.Fatalf("the call has no statement: %+v", offered)
	}
	p.models.use(s.session, llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{
		{Pattern: "ask as before", ToolCalls: []llm.MockToolCall{{ID: "old", Name: "ask_user", Args: args}}, FollowUpText: "Not asked."},
		{Pattern: "ask as offered", ToolCalls: []llm.MockToolCall{{ID: "now", Name: toolcontract.ToolCommand, Args: map[string]any{
			"command": recordrelations.SQLiteCommand(`"$db/records.db"`, offered.SQL),
		}}}, FollowUpText: "Asked."},
	}}))
	_, err := s.h.Sessions.Manager.Submissions.Prompt(t.Context(), s.session, "ask as before")
	testutil.FailErr(t, "call the removed tool", err)
	if got := s.toolTextOf(t, "old"); !strings.Contains(got, policycode.ToolNotOffered.String()) || !strings.Contains(got, offered.SQL) {
		t.Errorf("the refusal reads %s", got)
	}
	if _, question := s.openQuestion(t); question != nil {
		t.Errorf("the removed tool asked %+v", question)
	}
	_, err = s.h.Sessions.Manager.Submissions.Prompt(t.Context(), s.session, "ask as offered")
	testutil.FailErr(t, "run the offered statement", err)
	if _, question := s.openQuestion(t); question == nil || question.Prompt != prompt || !slices.Equal(question.Options, options) {
		t.Errorf("the chat shows %+v: %s", question, s.toolTextOf(t, "now"))
	}
}

// A question that cannot be asked stops nothing: the refusal names the column,
// and no question waits.
func TestAQuestionThatCannotBeAskedIsRefused(t *testing.T) {
	p := newProgramHost(t)
	insert := func(columns, values string) string {
		return recordsProgram("INSERT INTO user_questions(" + columns + ") VALUES (" + values + ")")
	}
	for name, c := range map[string]struct{ program, code string }{
		"empty":                     {insert("question", "'  '"), policycode.AskUserPromptRequired.String()},
		"too long":                  {insert("question", "'"+strings.Repeat("a", 801)+"'"), policycode.AskUserPromptTooLong.String()},
		"options for a text answer": {insert("question, options", "'Why?', json_array('a', 'b')"), policycode.AskUserOptionsForbidden.String()},
		"one option":                {insert("question, response_type, options", "'Which?', 'single_choice', json_array('a')"), policycode.AskUserOptionsRequired.String()},
		"secret without a name":     {insert("question, response_type", "'Password?', 'secret'"), policycode.AskUserSecretMetadataRequired.String()},
		"secret for a text answer":  {insert("question, secret", "'Password?', json_object('name', 'Password')"), policycode.AskUserSecretMetadataForbidden.String()},
		"beside another change":     {recordsProgram("BEGIN; " + asksWhich + "; INSERT INTO plan(label) VALUES ('beside'); COMMIT"), policycode.RecordTurnEndNotAlone.String()},
		"two questions":             {recordsProgram(asksWhich) + " && " + recordsProgram(asksWhich), policycode.RecordAfterTurnEnd.String()},
	} {
		t.Run(name, func(t *testing.T) {
			s := p.startsWorkers(t, c.program, wire.CreateSessionRequest{}, "")
			testutil.FailErr(t, "prompt", s.prompt(t.Context()))
			if got := s.toolText(t); !strings.Contains(got, c.code) {
				t.Errorf("the result is %s, want %s", got, c.code)
			}
			if got := s.plan(t); !slices.Equal(got, []string{seededPlan}) {
				t.Errorf("the plan became %v", got)
			}
			if _, question := s.openQuestion(t); (question != nil) != (name == "two questions") {
				t.Errorf("the chat shows %+v", question)
			}
		})
	}
}

// In Ask mode the agent may ask, but not for a secret.
func TestAskModeAsksForNoSecret(t *testing.T) {
	p := newProgramHost(t)
	s := p.startsWorkers(t, recordsProgram(recordRows["user_questions.insert_secret"].sql), wire.CreateSessionRequest{Mode: new(wire.SessionModeAsk)}, "")
	testutil.FailErr(t, "prompt", s.prompt(t.Context()))
	if got := s.toolText(t); !strings.Contains(got, policycode.SessionAskModeActive.String()) {
		t.Errorf("the result is %s", got)
	}
}

// The person enters a secret beside the chat. Its value is in no message, no
// record and no question, and the agent reads that the variable has it.
func TestASecretAnswerStaysWithTheHost(t *testing.T) {
	p := newProgramHost(t)
	s := p.startsWorkers(t, recordsProgram(recordRows["user_questions.insert_secret"].sql), wire.CreateSessionRequest{}, "")
	testutil.FailErr(t, "prompt", s.prompt(t.Context()))
	run, question := s.openQuestion(t)
	if question == nil || question.ResponseType != wire.FeedbackResponseSecret {
		t.Fatalf("the chat shows %+v: %s", question, s.toolText(t))
	}
	const value = "harbor-violet-7731-lantern"
	doJSON[json.RawMessage](t, s.h, http.MethodPost, "/v1/workflow-runs/"+run.ID+"/feedback/"+question.PhaseID+"/secret",
		wire.ResolveUserSecretRequest{SecretValue: value, ExpectedRevision: run.Revision}, http.StatusOK)
	testutil.WaitFor(t, "the answer in the transcript", func() bool { return len(s.said(t)) > 0 })

	p.models.use(s.session, llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
		Pattern: "read it back",
		ToolCalls: []llm.MockToolCall{{ID: "read-1", Name: toolcontract.ToolCommand, Args: map[string]any{
			"command": recordsProgram("SELECT state, answer, secret_variable FROM user_questions"),
		}}},
		FollowUpText: "Done.",
	}}}))
	_, err := s.h.Sessions.Manager.Submissions.Prompt(t.Context(), s.session, "read it back")
	testutil.FailErr(t, "read the question back", err)
	if got := s.toolTextOf(t, "read-1"); !strings.Contains(got, "answered") || !strings.Contains(got, "NOTES_PASSWORD") {
		t.Errorf("the question reads back as %s", got)
	}
	for _, query := range []string{
		`SELECT count(*) FROM messages WHERE instr(content, '` + value + `') > 0`,
		`SELECT count(*) FROM workflow_runs WHERE instr(vars_json, '` + value + `') > 0`,
		`SELECT count(*) FROM record_commits WHERE instr(quote(commit_requests) || quote(end_requests) || quote(end_outcome), '` + value + `') > 0`,
		`SELECT count(*) FROM event_log WHERE instr(quote(payload_json), '` + value + `') > 0`,
	} {
		var found int
		testutil.FailErr(t, query, s.h.DB.QueryRowContext(t.Context(), query).Scan(&found))
		if found != 0 {
			t.Errorf("the value is in %d rows of: %s", found, query)
		}
	}
}
