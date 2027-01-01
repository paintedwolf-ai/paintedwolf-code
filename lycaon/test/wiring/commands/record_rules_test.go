package commands

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/workerrecords"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// recordRow writes one row and names what changes when it is allowed. A row with
// needs is refused here for want of that state, after the rules have judged it.
type recordRow struct{ sql, changes, needs string }

const (
	countsPlan     = `SELECT count(*) FROM session_progress_items WHERE session_id = ?1 AND state = 'pending'`
	countsFindings = `SELECT count(*) FROM findings WHERE session_id = ?1`
	countsWorkers  = `SELECT count(*) FROM workers WHERE session_id = ?1`
	countsStops    = `SELECT count(*) FROM workers WHERE session_id = ?1 AND EXISTS (SELECT 1 FROM worker_rounds r JOIN worker_stops s ON s.worker_job_id = r.job_id WHERE r.worker_id = workers.id)`
	listsReserved  = `SELECT path FROM call_reservations WHERE agent IN (SELECT id FROM worker_jobs WHERE parent_session_id = ?1) ORDER BY path`
	countsAccounts = `SELECT count(*) FROM worker_result_dispositions d JOIN worker_results r ON r.id = d.result_id JOIN worker_jobs j ON j.id = r.worker_job_id WHERE j.parent_session_id = ?1 AND d.accounted_at IS NOT NULL`
	countsRequests = `SELECT count(*) FROM worker_decision_log WHERE parent_session_id = ?1 AND transition = 'opened'`
	countsAnswers  = `SELECT count(*) FROM worker_decision_log WHERE parent_session_id = ?1 AND transition = 'answered'`
	countsAsked    = `SELECT count(*) FROM workflow_runs WHERE session_id = ?1 AND json_extract(vars_json, '$.coordinator_ask') IS NOT NULL`
)

// recordRows has a row for each operation that the product declares.
var recordRows = map[string]recordRow{
	"workers.insert": {changes: countsWorkers, sql: strings.TrimSuffix(strings.TrimPrefix(
		insertsWorkers("path-explorer", readScope, "one"), `sqlite3 "$db/records.db" "BEGIN; `), `; COMMIT"`)},
	"workers.stop":                   {sql: "UPDATE workers SET stop = 'requested' WHERE name = 'helper'", changes: countsStops},
	"workers.results_ahead":          {sql: "UPDATE workers SET results_ahead = 2 WHERE name = 'helper'"},
	"path_reservations.reserve":      {sql: "INSERT INTO path_reservations(path) VALUES ('wanted.txt')", changes: listsReserved},
	"path_reservations.release":      {sql: "DELETE FROM path_reservations WHERE path = 'held.txt'", changes: listsReserved},
	"shared_findings.insert":         {sql: "INSERT INTO shared_findings(summary, ref) VALUES ('The notes have two lines.', 'notes.txt')", changes: countsFindings},
	"plan.insert":                    {sql: "INSERT INTO plan(label) VALUES ('check the notes')", changes: countsPlan},
	"plan.update":                    {sql: "UPDATE plan SET state = 'done' WHERE id = 1", changes: countsPlan},
	"plan.remove":                    {sql: "DELETE FROM plan WHERE id = 1", changes: countsPlan},
	"notes.insert":                   {sql: "INSERT INTO notes(text) VALUES ('The notes have two lines.')"},
	"instructions.insert":            {needs: "a worker that can go on", sql: "INSERT INTO instructions(worker_id, text) SELECT worker_id, 'Read them once more.' FROM workers WHERE name = 'helper'"},
	"plan_checks.insert":             {sql: "INSERT INTO plan_checks(plan_id, kind, artifact_kind, artifact_identity, artifact_version, selector, expected) VALUES (1, 'suite', 'source_tree', 'tree', '1', './...', 'pass')"},
	"scan_requests.insert":           {sql: "INSERT INTO scan_requests(categories) VALUES (json_array('security'))", changes: "SELECT count(*) FROM scan_requests WHERE session_id = ?1"},
	"result_acknowledgements.insert": {sql: "INSERT INTO result_acknowledgements(result_ref) SELECT result_ref FROM tasks WHERE state = 'done' AND accounted = 0", changes: countsAccounts},
	"decision_requests.insert":       {sql: "INSERT INTO decision_requests(question) VALUES ('Keep the notes?')", changes: countsRequests},
	"decision_answers.insert":        {sql: "INSERT INTO decision_answers(request_id, answer) SELECT request_id, 'Keep them.' FROM decision_requests WHERE state = 'waiting'", changes: countsAnswers},
	"user_questions.insert":          {sql: "INSERT INTO user_questions(question) VALUES ('Keep the notes?')", changes: countsAsked},
	"fanout_legs.insert":             {needs: "a run that plans workers", sql: "INSERT INTO fanout_legs(agent_type, subject, prompt, done_when) VALUES ('path-explorer', 'Notes', 'Read the notes', json_array('The notes are read'))"},
	"phase_exits.insert":             {needs: "a run in a phase", sql: "INSERT INTO phase_exits(transition_id) VALUES ('next')"},
	"verdicts.insert":                {needs: "a run in its review", sql: "INSERT INTO verdicts(verdict) VALUES (json_object('verdict', 'SELECTED'))"},
	repairsAVerdict:                  {needs: "a run in its review", sql: "UPDATE verdicts SET verdict = json_object('verdict', 'SELECTED') WHERE outcome = 'open'"},
	"workflow_compositions.insert":   {sql: strings.TrimSuffix(composesHotfix, ";")},
	"workflow_saves.insert":          {needs: "a composed workflow", sql: strings.TrimSuffix(savesHotfix, ";")},
	"workflow_proposals.insert":      {needs: "a composed workflow", sql: strings.TrimSuffix(proposesHotfix, ";")},
	"blueprint_plans.insert":         {needs: "a Blueprint", sql: "INSERT INTO blueprint_plans(blueprint_path) VALUES ('docs/plan.md')"},
	"user_questions.insert_secret":   {sql: "INSERT INTO user_questions(question, response_type, secret) VALUES ('What is the password?', 'secret', json_object('name', 'Notes password', 'purpose', 'Open the notes'))", changes: countsAsked},
}

// helper gives the session a worker "helper". It works on its round, or has
// finished it with a result that nobody has accounted for.
func (s *commandProgramSession) helper(t *testing.T, finished bool) {
	t.Helper()
	now, ctx := timelayout.Format(time.Now().UTC()), t.Context()
	child, job := "child-"+s.session, "job-"+s.session
	_, err := s.h.DB.ExecContext(ctx, `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, created_at, activity_at, updated_at, root_session_id)
		SELECT ?, project_id, owner_person_id, 'build', 'idle', id, ?, ?, ?, id FROM sessions WHERE id = ?`, child, now, now, now, s.session)
	testutil.FailErr(t, "insert the worker's session", err)
	records := workerrecords.New(s.h.DB)
	actor := workerrecords.Actor{SessionID: s.session, Role: workerrecords.RoleCoordinator, PrincipalID: s.session}
	w, err := records.CreateWorker(ctx, actor, workerrecords.Op{ID: "create-" + job}, workerrecords.WorkerSpec{
		Name: "helper", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: child,
	})
	testutil.FailErr(t, "create worker", err)
	_, err = s.h.DB.ExecContext(ctx, `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		SELECT ?, project_id, id, ?, 'implementer', 'running', 'prompt', 'brief', ? FROM sessions WHERE id = ?`, job, child, now, s.session)
	testutil.FailErr(t, "insert job", err)
	_, err = records.AdmitRound(ctx, actor, workerrecords.Op{ID: "admit-" + job}, w.WorkerID, workerrecords.RoundSpec{JobID: job, ExecutionTarget: "local"})
	testutil.FailErr(t, "admit round", err)
	if !finished {
		return
	}
	_, err = s.h.DB.ExecContext(ctx, `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', ?)`, "helper#1-"+s.session, job, now)
	testutil.FailErr(t, "insert result", err)
	_, err = db.New(s.h.DB).SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{SettledAt: db.NullString(now), JobID: job})
	testutil.FailErr(t, "settle round", err)
	_, err = s.h.DB.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete' WHERE id = ?`, job)
	testutil.FailErr(t, "finish the job", err)
}

const (
	answersAWorker  = "decision_answers.insert"
	repairsAVerdict = "verdicts.repair"
)

// verdictWaits leaves a refused verdict for its repair in the chat's run.
func (s *commandProgramSession) verdictWaits(t *testing.T) {
	t.Helper()
	_, err := s.h.DB.ExecContext(t.Context(), `UPDATE workflow_runs SET vars_json = json_set(vars_json, '$.review_repairs', json_array(json_object(
		'id', 'open-verdict', 'phase', current_phase, 'state', 'repairing', 'candidate', json_object('verdict', json_object('verdict', 'SELECTED')))))
		WHERE session_id = ?`, s.session)
	testutil.FailErr(t, "leave a refused verdict", err)
}

// helperAsks makes the worker "helper" wait for the answer to a question.
func (s *commandProgramSession) helperAsks(t *testing.T) {
	t.Helper()
	_, err := sessiondecisions.NewSQL(s.h.DB).Put(t.Context(), wire.WorkerDecisionRequest{
		ChildSessionID: "child-" + s.session, WorkerID: "job-" + s.session, Question: "Keep the notes?", BlockerClass: wire.WorkerBlockerDecision,
	})
	testutil.FailErr(t, "ask for the worker", err)
	_, err = s.h.DB.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'held', hold_reason = 'decision' WHERE id = ?`, "job-"+s.session)
	testutil.FailErr(t, "hold the worker", err)
}

// ruledCall is one attempt to change records in a session of its own.
type ruledCall struct {
	*commandProgramSession
	run func() error
}

// everywhere reads a column over the chat and its workers.
func (c ruledCall) everywhere(t *testing.T, query string) []string {
	t.Helper()
	return c.column(t, `WITH family AS (SELECT id FROM sessions WHERE root_session_id = ?1) `+query)
}

// result is what the call returned to the model.
func (c ruledCall) result(t *testing.T) string {
	t.Helper()
	for _, id := range c.everywhere(t, `SELECT id FROM family`) {
		msgs, err := c.h.Store.Transcript.GetMessages(t.Context(), id)
		testutil.FailErr(t, "read transcript", err)
		for _, msg := range msgs {
			if msg.ToolResult != nil && msg.ToolResult.ToolCallID == "program-1" {
				return msg.ToolResult.Content
			}
		}
	}
	t.Fatal("the call has no result")
	return ""
}

// cards runs the call and hands over each approval that waits, wherever in the
// chat it was asked, until the call ends or asked returns false. A card that is
// published again while it waits is still the same card.
func (c ruledCall) cards(t *testing.T, asked func(wire.CheckpointEvent) bool) <-chan error {
	t.Helper()
	stream, unsubscribe, err := c.h.Events.Subscribe(t.Context(), events.Subscription{Project: c.project, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe to checkpoints", err)
	defer unsubscribe()
	done := make(chan error, 1)
	go func() { done <- c.run() }()
	seen := map[string]bool{}
	for {
		select {
		case err := <-done:
			done <- err
			return done
		case env := <-stream:
			if env.Topic != wire.EventTopicCheckpoint {
				continue
			}
			raw, err := json.Marshal(env.Data)
			testutil.FailErr(t, "encode checkpoint event", err)
			var card wire.CheckpointEvent
			testutil.FailErr(t, "decode checkpoint event", json.Unmarshal(raw, &card))
			if card.Status != wire.CheckpointStatusPending || card.ToolApproval == nil || seen[card.ID] {
				continue
			}
			seen[card.ID] = true
			if !asked(card) {
				return done
			}
		}
	}
}

// card runs the call until its first approval waits.
func (c ruledCall) card(t *testing.T) (wire.CheckpointEvent, <-chan error) {
	t.Helper()
	var first wire.CheckpointEvent
	done := c.cards(t, func(card wire.CheckpointEvent) bool { first = card; return false })
	if first.ID == "" {
		t.Fatalf("the call ended without a card (%v): %s", <-done, c.result(t))
	}
	return first, done
}

// answer approves this one action, or declines it.
func (c ruledCall) answer(t *testing.T, card wire.CheckpointEvent, approve bool) {
	t.Helper()
	if !approve {
		c.decline(t, card)
		return
	}
	options := card.ToolApproval.Plan.Options
	once := slices.IndexFunc(options, func(option wire.ApprovalOption) bool {
		return option.Kind == wire.ApprovalOptionKind(hitl.ApprovalOptionCurrentAction)
	})
	if once < 0 {
		t.Fatalf("the card offers no yes for this action: %+v", options)
	}
	_, err := c.h.Sessions.Checkpoints.(*hitl.Checkpoints).Authority.ResolveApprovalOption(c.h.OwnerCtx(t, t.Context()), card.SessionID, card.ID, options[once].ID)
	testutil.FailErr(t, "approve", err)
}

// decline answers a card with no.
func (c ruledCall) decline(t *testing.T, card wire.CheckpointEvent) {
	t.Helper()
	_, err := c.h.Sessions.Checkpoints.ResolveCheckpoint(c.h.OwnerCtx(t, t.Context()), card.SessionID, card.ID, card.Kind, &hitl.DecisionResult{Approved: false}, nil)
	testutil.FailErr(t, "decline", err)
}

// inChat makes the call in a chat that has a plan and a worker, which still works
// if the call is to stop it.
func (p *programHost) inChat(t *testing.T, a ruledAttempt, rules string) ruledCall {
	t.Helper()
	s := p.withClient(t, llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
		Pattern: "run the program", ToolCalls: []llm.MockToolCall{{ID: "program-1", Name: a.calls, Args: a.args}}, FollowUpText: "Program finished.",
	}}}), wire.CreateSessionRequest{}, rules)
	s.coordinates(t)
	s.h.SeedProgress(t, t.Context(), s.session)
	testutil.FailErr(t, "orient", s.h.Workflows.Manager.Fanout.RecordBoardOrientReady(t.Context(), s.session, "program-orient"))
	s.helper(t, a.name != "workers.stop" && a.name != answersAWorker)
	if a.name == answersAWorker {
		s.helperAsks(t)
	}
	if a.name == repairsAVerdict {
		s.verdictWaits(t)
	}
	return ruledCall{s, func() error { return s.prompt(t.Context()) }}
}

// inWorker makes the call in a worker that has read the notes and holds a path.
func (p *programHost) inWorker(t *testing.T, a ruledAttempt, rules string) ruledCall {
	t.Helper()
	scripts := wiring.NewQueuedWorkerScripts()
	s := p.withClient(t, scripts.Mock(&p.h), wire.CreateSessionRequest{}, rules+"  - category: tool\n    pattern: workers.insert\n    effect: allow\n")
	s.add(t, a.files)
	s.link(t, a.links)
	s.orientCoordinator(t, wire.CreateSessionRequest{})
	scripts.Push("coordinator", wire.ToolCall{ID: "start-1", Name: toolcontract.ToolCommand, Args: map[string]any{
		"command": insertsWorkers("implementer", `{"mode":"write","paths":["notes.txt"]}`, "one"),
	}})
	scripts.Push("implementer",
		wire.ToolCall{ID: "read-1", Name: toolcontract.ToolCommand, Args: map[string]any{"command": "cat -n notes.txt"}},
		wire.ToolCall{ID: "program-1", Name: a.calls, Args: a.args},
		wiring.Delivery("complete-1", map[string]any{
			"leg_status": "partial", "summary": "Read the notes.",
			"objectives_met": []any{"Read the notes."}, "remaining_risk": []any{"No edit was requested."},
		}),
	)
	ctx := s.h.OwnerCtx(t, t.Context())
	testutil.FailErr(t, "start the worker", s.prompt(ctx))
	jobs := s.column(t, `SELECT id FROM worker_jobs WHERE parent_session_id = ?`)
	if len(jobs) != 1 {
		t.Fatalf("workers' jobs = %v, want one: %s", jobs, s.toolTextOf(t, "start-1"))
	}
	_, err := s.h.Boards.Calls.Reserve(ctx, s.session, []string{"held.txt"}, jobs[0])
	testutil.FailErr(t, "reserve a path for the worker", err)
	return ruledCall{s, func() error { return wiring.DrainPendingWorkerJobs(ctx, s.h, s.project, s.session) }}
}

// ruledAttempt is a call that the rules for its names judge, or no rule if it has
// none. title is what its card says.
type ruledAttempt struct {
	name, calls, changes, needs string
	names                       []string
	title                       string
	args                        map[string]any
	inWorker                    bool
	// files, and links by what they point to, are in the project before the
	// worker starts.
	files, links map[string]string
}

func (p *programHost) attempt(t *testing.T, a ruledAttempt, rules string) ruledCall {
	t.Helper()
	if a.inWorker {
		return p.inWorker(t, a, rules)
	}
	return p.inChat(t, a, rules)
}

// ruledAttempts has every operation that the product declares as a row, and the
// released tools that they stand for.
func ruledAttempts(t *testing.T) (attempts []ruledAttempt, tools []string) {
	t.Helper()
	for _, rel := range recordrelations.All() {
		if rel.Write == nil {
			continue
		}
		for _, op := range rel.Write.Operations {
			row, ok := recordRows[op.ID]
			if !ok {
				t.Errorf("%s has no row here", op.ID)
				continue
			}
			a := ruledAttempt{
				name: op.ID, calls: toolcontract.ToolCommand, changes: row.changes, needs: row.needs, args: map[string]any{"command": recordsProgram(row.sql)},
				inWorker: op.Owner[0].Role == recordrelations.OwnerWorkerLeg,
			}
			if op.Approval.Unjudged == "" {
				a.names, a.title = append([]string{op.ID}, op.ReleasedTools...), op.Approval.Title
			}
			attempts = append(attempts, a)
			tools = append(tools, op.ReleasedTools...)
		}
	}
	return attempts, tools
}

const recordCommits = `SELECT operation_id FROM record_commits WHERE session_id IN family`

// written is what the attempt can change, as it is now. The end of a worker's
// job releases its paths, so after it only the commits tell what the call did.
func (c ruledCall) written(t *testing.T, a ruledAttempt, ended bool) []string {
	t.Helper()
	out := c.everywhere(t, recordCommits)
	if a.changes != "" && !(ended && a.changes == listsReserved) {
		out = append(out, c.everywhere(t, a.changes)...)
	}
	return out
}

// A person's rule holds for a row by the lasting name of its operation and by
// each released tool that it stands for: a denied one writes nothing, and one
// that asks shows one card, which says the act and none of those names. A row
// that no rule can be about is judged by none.
func TestRulesForAToolHoldForItsRows(t *testing.T) {
	p := newProgramHost(t)
	attempts, tools := ruledAttempts(t)
	for _, a := range attempts {
		start := func(t *testing.T, effect string, names ...string) ruledCall {
			var rules strings.Builder
			for _, name := range names {
				fmt.Fprintf(&rules, "  - category: tool\n    pattern: %s\n    effect: %s\n", name, effect)
			}
			return p.attempt(t, a, rules.String())
		}
		if len(a.names) == 0 {
			t.Run(a.name+"/stands for no call", func(t *testing.T) {
				c := start(t, "deny", append(tools, a.name)...)
				testutil.FailErr(t, "run", c.run())
				if len(c.everywhere(t, recordCommits)) != 1 {
					t.Errorf("nothing was written: %s", c.result(t))
				}
			})
			continue
		}
		watch := func(t *testing.T, c ruledCall) func(when string, ended bool) {
			was := map[bool][]string{false: c.written(t, a, false), true: c.written(t, a, true)}
			return func(when string, ended bool) {
				t.Helper()
				if now := c.written(t, a, ended); !slices.Equal(now, was[ended]) {
					t.Errorf("%s: %v became %v", when, was[ended], now)
				}
			}
		}
		for _, name := range a.names {
			t.Run(a.name+"/denied as "+name, func(t *testing.T) {
				c := start(t, "deny", name)
				unchanged := watch(t, c)
				testutil.FailErr(t, "run", c.run())
				unchanged("denied", true)
				if got := c.result(t); !strings.Contains(got, policycode.ApprovalRuleDenied.String()) {
					t.Errorf("the refusal is %s", got)
				}
			})
		}
		t.Run(a.name+"/asked", func(t *testing.T) {
			c := start(t, "ask", a.names[0])
			unchanged := watch(t, c)
			card, done := c.card(t)
			pending, err := c.h.Sessions.Checkpoints.ListPending(t.Context(), card.SessionID, nil)
			testutil.FailErr(t, "list pending approvals", err)
			if len(pending) != 1 || card.ToolApproval.Plan.Presentation.Tool != a.title {
				t.Errorf("%d cards wait, the first about %+v", len(pending), card.ToolApproval.Plan.Presentation)
			}
			for _, target := range card.ToolApproval.Plan.Subject.Targets {
				if target.Details != nil || slices.ContainsFunc(a.names, func(name string) bool { return strings.Contains(target.Label, name) }) {
					t.Errorf("the card shows how the row is written: %+v", target)
				}
			}
			unchanged("while the card waits", false)
			c.decline(t, card)
			testutil.FailErr(t, "run", <-done)
			unchanged("declined", true)
		})
	}
}

// Without a rule of a person no posture asks about a row that changes no project
// file: writing a record as SQL is no reason for a question. A row that needs
// more than this chat has is refused before that, so its own test shows it.
func TestARowWithoutARuleAsksNothing(t *testing.T) {
	p := newProgramHost(t)
	attempts, _ := ruledAttempts(t)
	for _, posture := range gate.AllPostures() {
		p.usePosture(t, posture)
		for _, a := range attempts {
			if a.needs != "" {
				continue
			}
			t.Run(string(posture)+"/"+a.name, func(t *testing.T) {
				c := p.attempt(t, a, "")
				was := c.written(t, a, true)
				done := c.cards(t, func(card wire.CheckpointEvent) bool {
					t.Errorf("a card asks about %+v", card.ToolApproval.Plan.Presentation)
					c.decline(t, card)
					return true
				})
				testutil.FailErr(t, "run", <-done)
				if slices.Equal(c.written(t, a, true), was) {
					t.Errorf("nothing was written: %s", c.result(t))
				}
			})
		}
	}
}
