package app

import (
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

const longAgo = "2000-01-01T00:00:00Z"

// openWork is what an ended engine left of one chat for one start step.
type openWork struct {
	// leave stores the open work of a chat. Every ID it makes up starts with the chat's.
	leave func(t *testing.T, app *ServeApp, chat string)
	// refuse is the write the damaged chat's record refuses, as a trigger event
	// and its condition; ?chat stands for the chat's ID.
	refuse, when string
	// settled selects 1 once the work of chat ?1 is done.
	settled string
	// item selects the ID that the step reports for chat ?1, where the host made
	// the ID up. Any other ID starts with the chat's.
	item string
	// stored selects the rows that hold the work of ?chat, as a table and its
	// condition, where they are not the ones that refuse names.
	stored string
	// ownLog marks a step that writes what it could not settle to its own log.
	ownLog bool
	// alwaysReported marks work that a start ends as failed for every chat.
	alwaysReported bool
}

func insert(statement string) func(*testing.T, *ServeApp, string) {
	return func(t *testing.T, app *ServeApp, chat string) {
		t.Helper()
		_, err := app.DB.ExecContext(t.Context(), statement, chat, testdbseed.DefaultProjectID, longAgo)
		testutil.FailErr(t, "leave open work of "+chat, err)
	}
}

func inOrder(steps ...func(*testing.T, *ServeApp, string)) func(*testing.T, *ServeApp, string) {
	return func(t *testing.T, app *ServeApp, chat string) {
		t.Helper()
		for _, step := range steps {
			step(t, app, chat)
		}
	}
}

// unreadable puts values that no reader of the step expects into every time and
// JSON column of the work that a chat left open.
func (w openWork) unreadable(t *testing.T, app *ServeApp, chat string) {
	t.Helper()
	stored := w.stored
	if stored == "" {
		_, table, _ := strings.Cut(w.refuse, " ON ")
		stored = table + " WHERE " + strings.ReplaceAll(w.when, "OLD.", "")
	}
	table, where, _ := strings.Cut(strings.ReplaceAll(stored, "?chat", "'"+chat+"'"), " WHERE ")
	var columns string
	testutil.FailErr(t, "list the columns of "+table, app.DB.QueryRowContext(t.Context(), `SELECT group_concat(name) FROM pragma_table_info(?)`, table).Scan(&columns))
	spoiled := 0
	for _, column := range strings.Split(columns, ",") {
		value := "unreadable"
		switch {
		case strings.HasSuffix(column, "_json"):
			value = `"unreadable"`
		case !strings.HasSuffix(column, "_at"):
			continue
		}
		// A column whose own constraint refuses the value cannot hold it.
		result, err := app.DB.ExecContext(t.Context(), fmt.Sprintf(`UPDATE OR IGNORE %s SET %s = ? WHERE %s`, table, column, where), value)
		if err != nil {
			continue
		}
		changed, err := result.RowsAffected()
		testutil.FailErr(t, "count the spoiled rows of "+table, err)
		spoiled += int(changed)
	}
	if spoiled == 0 {
		t.Errorf("no stored value of %s in %s was spoiled", chat, table)
	}
}

func openTurn(t *testing.T, app *ServeApp, chat string) {
	t.Helper()
	_, err := app.Sessions.Store.Turns.BeginTurn(t.Context(), store.TurnStart{
		SessionID: chat, ProjectID: testdbseed.DefaultProjectID, Origin: store.TurnOriginGroundingRetry, InputJSON: "{}",
		SubmissionIDs: []string{testdbseed.InsertPromptReceipt(t, app.DB, chat, string(store.TurnOriginGroundingRetry))},
	})
	testutil.FailErr(t, "begin turn", err)
}

func workflowRun(t *testing.T, app *ServeApp, chat string) {
	t.Helper()
	testdbseed.InsertWorkflowRun(t, app.DB, chat+"-run", chat, testdbseed.DefaultProjectID)
}

func workerJob(t *testing.T, app *ServeApp, chat string) {
	t.Helper()
	testdbseed.InsertChildSession(t, app.DB, chat+"-worker", chat)
	testdbseed.InsertWorkerJob(t, app.DB, chat+"-job", chat+"-worker")
	insert(`UPDATE worker_jobs SET parent_session_id = ?1 WHERE id = ?1 || '-job'`)(t, app, chat)
}

func answeredTurn(t *testing.T, app *ServeApp, chat string) {
	t.Helper()
	ctx, st := t.Context(), app.Sessions.Store
	turn, err := st.Turns.BeginTurn(ctx, store.TurnStart{
		SessionID: chat, ProjectID: testdbseed.DefaultProjectID, Origin: store.TurnOriginUser, InputJSON: "{}",
		SubmissionIDs: []string{testdbseed.InsertPromptReceipt(t, app.DB, chat, string(store.TurnOriginUser))},
	})
	testutil.FailErr(t, "begin turn", err)
	answer := api.Message{ID: chat + "-answer", Role: api.MessageRoleAssistant, Content: "Complete.", Visibility: api.MessageVisibilityInternal}
	testutil.FailErr(t, "append draft", st.Transcript.AppendMessages(ctx, chat, answer))
	_, err = st.Turns.SettleModelOutput(ctx, store.ModelOutput{ID: chat + "-output", TurnAttemptID: turn.Attempt.ID, SessionID: chat, Iteration: 1, MessageID: answer.ID, Content: answer.Content})
	testutil.FailErr(t, "settle output", err)
	answer.Visibility = api.MessageVisibilityTranscript
	_, _, err = st.Transcript.StoreAnswer(ctx, chat, answer.ID, storetest.With(answer), nil)
	testutil.FailErr(t, "store answer", err)
}

func unansweredCall(t *testing.T, app *ServeApp, chat string) {
	t.Helper()
	testutil.FailErr(t, "append call", app.Sessions.Store.Transcript.AppendMessages(t.Context(), chat, api.Message{
		ID: chat + "-calls", Role: api.MessageRoleAssistant, Kind: api.MessageKindDraft, Content: "Reading.",
		ToolCalls: []api.ToolCall{{ID: chat + "-call", Name: "command"}},
	}))
	insert(`INSERT INTO invocation_receipts (id, project_id, session_id, assistant_message_id, tool_call_id, tool_name,
		contract_digest, args_digest, owner, lifecycle, reversibility, evidence_policy, recovery_policy, status, invoked, started_at, settled_at)
		VALUES (?1 || '-receipt', ?2, ?1, ?1 || '-calls', ?1 || '-call', 'command', 'd', 'd', 'native', 'ephemeral_control', 'irreversible', 'control', 'none', 'interrupted', 1, ?3, ?3)`)(t, app, chat)
}

func interruptedSave(t *testing.T, app *ServeApp, chat string) {
	t.Helper()
	testutil.FailErr(t, "leave an interrupted save", app.Sessions.Store.Evidence.RecordProgramPublicationFallback(t.Context(),
		evidence.ProgramProvenanceTarget{SessionID: chat, ChatSessionID: chat}, evidence.ProgramHTTPProvenance{DirectWriteID: chat + "-write", Tool: "python"}))
}

func savedCheckpoint(status string) func(*testing.T, *ServeApp, string) {
	return insert(`INSERT INTO checkpoints (id, session_id, project_id, kind, status, created_at)
		VALUES (?1 || '-checkpoint', ?1, ?2, 'tool_approval', '` + status + `', ?3)`)
}

var openWorkOfStep = map[string]openWork{
	"session-turns": {
		leave:  inOrder(openTurn, insert(`UPDATE sessions SET status = 'busy' WHERE id = ?1`)),
		refuse: "UPDATE OF status ON sessions", when: "OLD.id = ?chat",
		stored:  "turns WHERE session_id = ?chat",
		settled: `SELECT status = 'idle' FROM sessions WHERE id = ?1`,
	},
	"process-runs": {
		leave: insert(`INSERT INTO process_runs (handle, attempt, session_id, incarnation, mode, command, started_at)
			VALUES (?1 || '-run', 1, ?1, 'ended engine', 'background', 'sleep 1', ?3)`),
		refuse: "UPDATE ON process_runs", when: "OLD.session_id = ?chat",
		settled: `SELECT outcome = 'lost' FROM process_runs WHERE session_id = ?1`,
	},
	"transcript-invocations": {
		leave: unansweredCall, refuse: "INSERT ON messages", when: "NEW.session_id = ?chat",
		stored:  "invocation_receipts WHERE session_id = ?chat",
		settled: `SELECT count(*) FROM messages WHERE session_id = ?1 AND tool_result_call_id = ?1 || '-call'`,
	},
	"answered-turns": {
		leave: answeredTurn, refuse: "INSERT ON turn_attempt_closeouts",
		when:    "(SELECT turn.session_id FROM turn_attempts attempt JOIN turns turn ON turn.id = attempt.turn_id WHERE attempt.id = NEW.turn_attempt_id) = ?chat",
		stored:  "turn_attempts WHERE turn_id IN (SELECT id FROM turns WHERE session_id = ?chat)",
		item:    `SELECT id FROM turns WHERE session_id = ?1`,
		settled: `SELECT count(*) FROM turn_attempt_closeouts c JOIN turn_attempts a ON a.id = c.turn_attempt_id JOIN turns t ON t.id = a.turn_id WHERE t.session_id = ?1`,
	},
	"record-commits": {
		leave: insert(`INSERT INTO record_commits (session_id, operation_id, position, tool_call_id, principal, state, end_requests, holder, fence, created_at)
			VALUES (?1, ?1 || '-operation', 1, 'call', 'agent', 'committed', '{}', 'ended engine', 1, ?3)`),
		refuse: "UPDATE ON record_commits", when: "OLD.session_id = ?chat",
		settled: `SELECT set_aside = 'requests_unreadable' FROM record_commits WHERE session_id = ?1`,
	},
	"python-changes": {
		leave: insert(`INSERT INTO python_settlements (execution_id, session_id, tool_call_id, outcome, record_json)
			VALUES (?1 || '-execution', ?1, 'call', 'decided', '{}')`),
		refuse: "UPDATE ON python_settlements", when: "OLD.session_id = ?chat",
		settled: `SELECT outcome != 'decided' FROM python_settlements WHERE session_id = ?1`,
	},
	"approval-operations": {
		leave: inOrder(savedCheckpoint("canceled"), insert(`INSERT INTO approval_operations (checkpoint_id, session_id, option_id, option_json, status, created_at)
			VALUES (?1 || '-checkpoint', ?1, 'once', '{}', 'prepared', ?3)`)),
		refuse: "UPDATE ON approval_operations", when: "OLD.session_id = ?chat",
		settled: `SELECT status = 'rolled_back' FROM approval_operations WHERE session_id = ?1`,
	},
	"chat-grants": {
		leave: insert(`INSERT INTO chat_grants (chat_session_id, id, checkpoint_id, delta_json, created_at, expires_at)
			VALUES (?1, ?1 || '-grant', 'gone', CASE WHEN ?1 LIKE '%damaged%' THEN '{"kind":"grant","grant":"unreadable"}' ELSE '{"kind":"grant"}' END,
				?3, CASE WHEN ?1 LIKE '%damaged%' THEN NULL ELSE ?3 END)`),
		stored:  "chat_grants WHERE chat_session_id = ?chat",
		settled: `SELECT count(*) = 0 FROM chat_grants WHERE chat_session_id = ?1`,
	},
	"pending-checkpoints": {
		leave: savedCheckpoint("pending"), refuse: "UPDATE ON checkpoints", when: "OLD.session_id = ?chat",
		settled: `SELECT status = 'expired' FROM checkpoints WHERE session_id = ?1`,
	},
	"rewind-operations": {
		leave: insert(`INSERT INTO rewind_operations (id, session_id, anchor_message_id, input_digest, project_dir, status, created_at, updated_at)
			VALUES (?1 || '-rewind', ?1, 'message', 'digest', '', 'prepared', ?3, ?3)`),
		refuse: "UPDATE ON rewind_operations", when: "OLD.session_id = ?chat",
		settled:        `SELECT status = 'diverged' FROM rewind_operations WHERE session_id = ?1`,
		alwaysReported: true,
	},
	"held-worker-jobs": {
		leave:  inOrder(workerJob, insert(`UPDATE worker_jobs SET status = 'held', hold_reason = 'pause', workflow_run_id = 'gone' WHERE id = ?1 || '-job'`)),
		refuse: "UPDATE ON worker_jobs", when: "OLD.id = ?chat || '-job'",
		settled: `SELECT status = 'canceled' FROM worker_jobs WHERE id = ?1 || '-job'`,
	},
	"worker-merge-applies": {
		leave: inOrder(workerJob, insert(`UPDATE worker_jobs SET status = 'complete', completed_at = ?3, merge_status = 'applying',
			merge_claim_token = 'ended engine', merge_lease_expires_at = ?3 WHERE id = ?1 || '-job'`)),
		refuse: "UPDATE ON worker_jobs", when: "OLD.id = ?chat || '-job'",
		settled: `SELECT merge_status IS NOT 'applying' FROM worker_jobs WHERE id = ?1 || '-job'`,
	},
	"blueprint-launches": {
		leave:  insert(`INSERT INTO session_workflow_scaffold (session_id, vars_json, updated_at) VALUES (?1, '{"blueprint_launching":true}', ?3)`),
		refuse: "DELETE ON sessions", when: "OLD.id = ?chat",
		stored:  "session_workflow_scaffold WHERE session_id = ?chat",
		settled: `SELECT count(*) = 0 FROM sessions WHERE id = ?1`,
	},
	"source-file-requests": {
		leave: insert(`INSERT INTO source_file_requests (id, project_id, person_id, operation, method, uri, session_id, body, input_digest, root_scope, state, phase, created_at, updated_at)
			VALUES (?1 || '-request', ?2, (SELECT id FROM people WHERE role = 'owner'), 'undoProjectSourceHistory', 'POST', '/', ?1, x'', '', '', 'running', 'applying', ?3, ?3)`),
		refuse: "UPDATE ON source_file_requests", when: "OLD.session_id = ?chat",
		settled: `SELECT state = 'interrupted' FROM source_file_requests WHERE session_id = ?1`,
	},
	"workflow-verdicts": {
		leave: inOrder(workflowRun, insert(`INSERT INTO workflow_verdict_operations (tool_call_id, run_id, source_revision, phase, input_digest, evidence_record_id, evidence_json, status, created_at, updated_at)
			VALUES (?1 || '-verdict', ?1 || '-run', 1, 'test-phase', 'digest', ?1 || '-evidence', '"unreadable"', 'prepared', ?3, ?3)`)),
		refuse: "UPDATE ON workflow_verdict_operations", when: "OLD.run_id = ?chat || '-run'",
		settled: `SELECT status = 'diverged' FROM workflow_verdict_operations WHERE run_id = ?1 || '-run'`,
	},
	"workflow-teardowns": {
		leave: inOrder(workflowRun, insert(`INSERT INTO workflow_teardown_operations (id, run_id, source_revision, cancel_scope, created_at, updated_at)
			VALUES (?1 || '-teardown', ?1 || '-run', 1, 'none', ?3, ?3)`)),
		refuse: "UPDATE ON workflow_teardown_operations", when: "OLD.run_id = ?chat || '-run'",
		settled: `SELECT status = 'complete' FROM workflow_teardown_operations WHERE run_id = ?1 || '-run'`,
	},
	"workflow-open-runs": {
		leave: workflowRun, refuse: "UPDATE ON workflow_runs", when: "OLD.session_id = ?chat", ownLog: true,
		settled: `SELECT status = 'paused' FROM workflow_runs WHERE session_id = ?1`,
	},
	"agent-wait-leases": {
		leave: inOrder(insert(`INSERT INTO watch_session_state (session_id, stopped_at) VALUES (?1, ?3)`),
			insert(`INSERT INTO wait_leases (id, session_id, project_id, root_session_id, tool_call_id, profile_id, status, until_complete, conditions_json, created_at, updated_at)
			VALUES (?1 || '-lease', ?1, ?2, ?1, 'call', 'implementer', 'armed', 0, '[]', ?3, ?3)`)),
		refuse: "UPDATE ON wait_leases", when: "OLD.session_id = ?chat",
		settled: `SELECT status = 'canceled' FROM wait_leases WHERE session_id = ?1`,
	},
	"watch-query-subscriptions": {
		leave: insert(`INSERT INTO watch_query_subscriptions (watch_id, handle, project_id, session_id, sql_text, mode, delivery_mode, state, anchor_time, updated_at)
			VALUES (?1 || '-query', ?1 || '-query', ?2, ?1, 'SELECT 1', 'change', 'wait', 'armed', ?3, ?3)`),
		refuse: "UPDATE ON watch_query_subscriptions", when: "OLD.session_id = ?chat",
		settled: `SELECT state = 'terminal' FROM watch_query_subscriptions WHERE session_id = ?1`,
	},
	"command-output-publications": {
		leave: interruptedSave, refuse: "DELETE ON invocation_program_publication_fallbacks", when: "OLD.session_id = ?chat",
		settled: `SELECT count(*) = 0 FROM invocation_program_publication_fallbacks WHERE session_id = ?1`,
	},
}

// stepsWithoutChats says why a registered step has no damaged chat here.
var stepsWithoutChats = map[string]string{
	"tool-invocations":             "one statement ends the calls of every chat",
	"source-command-windows":       "one statement ends the windows of every chat",
	"briefing-attempts":            "one statement fails the open attempts",
	"llm-call-receipts":            "one statement settles the open calls",
	"git-commits":                  "index locks belong to repositories",
	"source-mutations":             "file journals belong to projects, and later steps build on their files",
	"editor-documents":             "document journals belong to projects, and later steps build on their files",
	"extension-operations":         "extension files belong to the device and projects",
	"project-promotions":           "saves belong to projects",
	"project-removals":             "removals belong to projects; telling a chat may wait for its next turn",
	"owed-results":                 "it asks in memory which chats to wake",
	"agent-presence-worker-drafts": "it fills a list in memory",
	"worker-views":                 "worker folders: TestStartSettlesTheWorkersBesideADamagedOne",
	"workflow-review-repairs":      "transcripts: TestStartRepairsTheReviewsBesideADamagedOne",
	"preparing-sessions":           "preparation runs in the background and shows its failure on its chat",
	"prompt-submissions":           "turns run in the background: TestStartRunsThePromptsBesideADamagedOne",
	"home-starts":                  "launches run in the background: TestResumeUnfinishedGoesOnBesideADamagedOne",
}

// Every start step settles the healthy chat beside one whose record refuses the
// write and one whose stored work cannot be read, and names no healthy one, so
// that no chat decides whether the engine starts.
func TestEveryStartStepSettlesTheChatsBesideADamagedOne(t *testing.T) {
	testutil.SkipIfShort(t, "assembles the full app graph")
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	app, err := Build(t.Context(), testBuildConfig(t, configlayout.FindModuleRoot()))
	testutil.FailErr(t, "build", err)
	t.Cleanup(func() { _ = app.Close() })

	damaged := func(step string) string { return "a-damaged-" + step }
	unreadable := func(step string) string { return "a-unreadable-" + step }
	healthy := func(step string) string { return "b-healthy-" + step }
	testdbseed.InsertProjectRoot(t, app.DB, testdbseed.DefaultProjectID, t.TempDir())
	for step, work := range openWorkOfStep {
		for _, chat := range []string{damaged(step), unreadable(step), healthy(step)} {
			testdbseed.InsertSession(t, app.DB, chat, testdbseed.DefaultProjectID)
			work.leave(t, app, chat)
		}
		work.unreadable(t, app, unreadable(step))
		if work.refuse == "" {
			continue
		}
		_, err := app.DB.ExecContext(t.Context(), fmt.Sprintf(`CREATE TRIGGER "%s" BEFORE %s WHEN %s BEGIN SELECT RAISE(ABORT, 'damaged'); END`,
			uuid.NewString(), work.refuse, strings.ReplaceAll(work.when, "?chat", "'"+damaged(step)+"'")))
		testutil.FailErr(t, "damage a chat for "+step, err)
	}

	ran := map[string]bool{}
	for _, phase := range []bootrecovery.Phase{bootrecovery.PhaseBuild, bootrecovery.PhaseServe} {
		report, err := app.recovery.Run(t.Context(), phase)
		testutil.FailErr(t, "run "+string(phase)+" phase", err)
		for _, outcome := range report.Outcomes {
			ran[outcome.Name] = true
			work, seeded := openWorkOfStep[outcome.Name]
			if (stepsWithoutChats[outcome.Name] != "") == seeded {
				t.Errorf("step %s needs a damaged and a healthy chat, or else the reason it has none", outcome.Name)
			}
			if outcome.Err != nil || outcome.Skipped() {
				t.Errorf("step %s: fault %v, blocked by %v", outcome.Name, outcome.Err, outcome.Blocked)
			}
			if !seeded {
				continue
			}
			named, reported, unread := false, damaged(outcome.Name), unreadable(outcome.Name)
			if work.item != "" {
				for _, id := range []*string{&reported, &unread} {
					testutil.FailErr(t, "read the ID of the damaged item", app.DB.QueryRowContext(t.Context(), work.item, *id).Scan(id))
				}
			}
			for _, item := range outcome.Unsettled {
				switch {
				case strings.HasPrefix(item.ID, reported):
					named = true
				case strings.HasPrefix(item.ID, unread):
				case !work.alwaysReported || !strings.HasPrefix(item.ID, healthy(outcome.Name)):
					t.Errorf("step %s reports %s %s: %v", outcome.Name, item.Kind, item.ID, item.Err)
				}
			}
			if !named && !work.ownLog {
				t.Errorf("step %s does not name the damaged chat", outcome.Name)
			}
			if !chatSettled(t, app.DB, work.settled, healthy(outcome.Name)) {
				t.Errorf("step %s left the healthy chat", outcome.Name)
			}
			if chatSettled(t, app.DB, work.settled, damaged(outcome.Name)) {
				t.Errorf("step %s settled the damaged chat, so this case damages nothing", outcome.Name)
			}
		}
	}
	for step := range openWorkOfStep {
		if !ran[step] {
			t.Errorf("step %s is not registered", step)
		}
	}
}

func chatSettled(t *testing.T, database db.ReadHandle, query, chat string) bool {
	t.Helper()
	var settled bool
	testutil.FailErr(t, "read the work of "+chat, database.QueryRowContext(t.Context(), "SELECT COALESCE(("+query+"), 0)", chat).Scan(&settled))
	return settled
}
