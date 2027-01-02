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
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workflow/review"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// recordRow writes one row and names what changes when it is allowed.
type recordRow struct {
	sql, changes string
	posture      wire.SessionPosture
	// chat leaves the chat as the row needs it, and returns what {it} in sql
	// stands for. Without it, the chat has a worker with an unread result.
	chat func(*testing.T, *programHost, *commandProgramSession) string
	// refused is the code with which the host answers the row once it is allowed,
	// for a row that the chat here gives no ground for.
	refused policycode.Code
}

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
	countsTold     = `SELECT count(*) FROM worker_messages m JOIN workers w ON w.id = m.worker_id WHERE w.session_id = ?1`
	// A worker that could not deliver with the row delivers afterwards.
	countsDeliveries = `SELECT count(*) FROM worker_deliveries WHERE job_id IN (SELECT id FROM worker_jobs WHERE parent_session_id = ?1) AND tool_call_id = 'program-1'`
	countsDecisions  = `SELECT count(*) FROM result_decisions WHERE session_id = ?1 AND outcome IN ('landed', 'rejected', 'shelved')`
	countsWatches    = `SELECT count(*) FROM watch_registrations WHERE session_id = ?1`
	readsPhase       = `SELECT current_phase FROM workflow_runs WHERE session_id = ?1 ORDER BY id`
)

func finishedHelper(t *testing.T, _ *programHost, s *commandProgramSession) string {
	t.Helper()
	s.helper(t, true)
	return ""
}

func workingHelper(t *testing.T, _ *programHost, s *commandProgramSession) string {
	t.Helper()
	s.helper(t, false)
	return ""
}

func waitingHelper(t *testing.T, _ *programHost, s *commandProgramSession) string {
	t.Helper()
	s.helper(t, false)
	s.helperAsks(t)
	return ""
}

// changedFile has a worker change a file, and returns its result.
func changedFile(t *testing.T, p *programHost, s *commandProgramSession) string {
	t.Helper()
	scripts := wiring.NewQueuedWorkerScripts()
	p.models.use(s.session, scripts.Mock(&p.h))
	scripts.Push("implementer",
		wire.ToolCall{ID: "write-1", Name: toolcontract.ToolCommand, Args: map[string]any{"command": "printf 'third note\\n' > third.txt"}},
		wiring.Delivery("complete-1", map[string]any{"leg_status": "complete", "summary": "Wrote the third note.", "objectives_met": []any{"Wrote the third note."}}),
	)
	ctx := s.h.OwnerCtx(t, t.Context())
	sess, err := s.h.Store.Sessions.Get(ctx, s.session)
	testutil.FailErr(t, "load session", err)
	_, err = s.h.StartWorker(t, s.h.CoordinatorToolContext(t, ctx, sess, s.dir), wiring.TaskToolArgs("implementer", "Write the third note.", "third.txt"))
	testutil.FailErr(t, "start the worker", err)
	testutil.FailErr(t, "run the worker", wiring.DrainPendingWorkerJobs(ctx, s.h, s.project, s.session))
	results := s.column(t, `SELECT r.id FROM worker_results r JOIN worker_jobs j ON j.id = r.worker_job_id WHERE j.parent_session_id = ?`)
	if len(results) != 1 {
		t.Fatalf("the worker left the results %v, want one", results)
	}
	return results[0]
}

// inPhase has the chat run a workflow that is in the phase.
func inPhase(workflow, phase string) func(*testing.T, *programHost, *commandProgramSession) string {
	return func(t *testing.T, _ *programHost, s *commandProgramSession) string {
		t.Helper()
		s.startsWorkflow(t, workflow, phase)
		return ""
	}
}

// refusedVerdict leaves the review of a workflow with a verdict to repair.
func refusedVerdict(t *testing.T, _ *programHost, s *commandProgramSession) string {
	t.Helper()
	run := s.startsWorkflow(t, "options", "judge")
	_, err := s.h.Workflows.Manager.Verdicts.DecideCoordinatorVerdict(t.Context(), review.CoordinatorVerdict{
		SessionID: s.session, RunID: run.ID, Phase: "judge", OperationID: "first", AttemptID: "first", ResponseID: "first",
		Submission: map[string]any{"verdict": map[string]any{"verdict": "UNDECIDED"}},
	})
	if got := toolrejection.AsToolReject(err); got == nil || got.Data["open_verdict"] == nil {
		t.Fatalf("no verdict is open to repair: %v", err)
	}
	return ""
}

// composedWorkflow leaves the chat with a workflow of its own.
func composedWorkflow(t *testing.T, p *programHost, s *commandProgramSession) string {
	t.Helper()
	s.runs(t, p, recordsScript(composesHotfix))
	return ""
}

// recordRows has a row for each operation that the product declares.
var recordRows = map[string]recordRow{
	"workers.insert": {changes: countsWorkers, sql: strings.TrimSuffix(strings.TrimPrefix(
		insertsWorkers("path-explorer", readScope, "one"), `sqlite3 "$db/records.db" "BEGIN; `), `; COMMIT"`)},
	"workers.stop":                 {sql: "UPDATE workers SET stop = 'requested' WHERE name = 'helper'", changes: countsStops, chat: workingHelper},
	"instructions.insert":          {sql: "INSERT INTO instructions(worker_id, text) VALUES ('helper', 'Read the second note too.')", changes: countsTold, chat: workingHelper},
	"notes.insert":                 {sql: "INSERT INTO notes(text) VALUES ('The notes have two lines.')", changes: countsTold},
	"deliveries.insert":            {sql: "INSERT INTO deliveries(leg_status, summary, objectives_met, remaining_risk) VALUES ('partial', 'Read the notes.', json_array('Read the notes.'), json_array('No edit was requested.'))", changes: countsDeliveries},
	"landings.insert":              {sql: "INSERT INTO landings(overlay_id) VALUES ('{it}')", changes: countsDecisions, chat: changedFile},
	"rejections.insert":            {sql: "INSERT INTO rejections(overlay_id, reason) VALUES ('{it}', 'Not needed.')", changes: countsDecisions, chat: changedFile},
	"shelvings.insert":             {sql: "INSERT INTO shelvings(overlay_id, reason) VALUES ('{it}', 'Kept for later.')", changes: countsDecisions, chat: changedFile},
	"workers.results_ahead":        {sql: "UPDATE workers SET results_ahead = 2 WHERE name = 'helper'"},
	"path_reservations.reserve":    {sql: "INSERT INTO path_reservations(path) VALUES ('wanted.txt')", changes: listsReserved},
	"path_reservations.release":    {sql: "DELETE FROM path_reservations WHERE path = 'held.txt'", changes: listsReserved},
	"shared_findings.insert":       {sql: "INSERT INTO shared_findings(summary, ref) VALUES ('The notes have two lines.', 'notes.txt')", changes: countsFindings},
	"plan.insert":                  {sql: "INSERT INTO plan(label) VALUES ('check the notes')", changes: countsPlan},
	"plan.update":                  {sql: "UPDATE plan SET state = 'done' WHERE id = 1", changes: countsPlan},
	"plan.remove":                  {sql: "DELETE FROM plan WHERE id = 1", changes: countsPlan},
	"plan_checks.insert":           {sql: "INSERT INTO plan_checks(plan_id, kind, artifact_kind, artifact_identity, artifact_version, selector, expected) VALUES (1, 'suite', 'source_tree', 'tree', '1', './...', 'pass')"},
	"scan_requests.insert":         {sql: "INSERT INTO scan_requests(categories) VALUES (json_array('security'))", changes: "SELECT count(*) FROM scan_requests WHERE session_id = ?1"},
	"standing_watches.propose":     {sql: "INSERT INTO standing_watches(name, prompt, conditions) VALUES ('hourly', 'Read what is new', json_array(json_object('kind', 'timer', 'every_minutes', 60)))", changes: countsWatches},
	"fanout_legs.insert":           {sql: "INSERT INTO fanout_legs(agent_type, subject, prompt, done_when) VALUES ('path-explorer', 'Packages', 'List the top-level packages', json_array('Every package is named'))", posture: wire.SessionPostureOrchestrate, chat: inPhase("recon-pack", "plan")},
	"phase_exits.insert":           {sql: "INSERT INTO phase_exits(transition_id) VALUES ('report')", changes: readsPhase, posture: wire.SessionPostureOrchestrate, chat: inPhase("recon-pack", "reconcile")},
	"verdicts.insert":              {sql: "INSERT INTO verdicts(verdict) VALUES (json_object('verdict', 'UNDECIDED'))", posture: wire.SessionPostureOrchestrate, chat: inPhase("options", "judge"), refused: policycode.SubmitVerdictInvalid},
	"verdicts.repair":              {sql: "UPDATE verdicts SET verdict = json_object('verdict', 'NOT DECIDED') WHERE outcome = 'open'", posture: wire.SessionPostureOrchestrate, chat: refusedVerdict, refused: policycode.SubmitVerdictInvalid},
	"workflow_compositions.insert": {sql: strings.TrimSuffix(composesHotfix, ";")},
	"workflow_saves.insert":        {sql: strings.TrimSuffix(savesHotfix, ";"), chat: composedWorkflow},
	"workflow_proposals.insert":    {sql: strings.TrimSuffix(proposesHotfix, ";"), chat: composedWorkflow},
	"blueprint_plans.insert": {sql: "INSERT INTO blueprint_plans(blueprint_path) VALUES ('{it}')", posture: wire.SessionPostureBuild, chat: func(t *testing.T, _ *programHost, s *commandProgramSession) string {
		t.Helper()
		return s.blueprint(t, true)
	}},
	"result_acknowledgements.insert": {sql: "INSERT INTO result_acknowledgements(result_ref) SELECT result_ref FROM tasks WHERE state = 'done' AND accounted = 0", changes: countsAccounts},
	"decision_requests.insert":       {sql: "INSERT INTO decision_requests(question) VALUES ('Keep the notes?')", changes: countsRequests},
	"decision_answers.insert":        {sql: "INSERT INTO decision_answers(request_id, answer) SELECT request_id, 'Keep them.' FROM decision_requests WHERE state = 'waiting'", changes: countsAnswers, chat: waitingHelper},
	"user_questions.insert":          {sql: "INSERT INTO user_questions(question) VALUES ('Keep the notes?')", changes: countsAsked},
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

const answersAWorker = "decision_answers.insert"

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

// prepares leaves the chat as the row needs it, and returns the program that
// writes the row there.
func (r recordRow) prepares(t *testing.T, p *programHost, s *commandProgramSession) string {
	t.Helper()
	chat := r.chat
	if chat == nil {
		chat = finishedHelper
	}
	return recordsProgram(strings.ReplaceAll(r.sql, "{it}", chat(t, p, s)))
}

// inChat writes the row in a chat that has a plan.
func (p *programHost) inChat(t *testing.T, a ruledAttempt, rules string) ruledCall {
	t.Helper()
	request := wire.CreateSessionRequest{Posture: a.row.posture}
	s := p.withClient(t, programModel(a.args), request, rules)
	s.orientCoordinator(t, request)
	program := a.row.prepares(t, p, s)
	p.models.use(s.session, programModel(map[string]any{"command": program}))
	return ruledCall{s, func() error { return s.prompt(t.Context()) }}
}

// inWorker makes the call in a worker that has read the notes and holds a path.
func (p *programHost) inWorker(t *testing.T, a ruledAttempt, rules string) ruledCall {
	t.Helper()
	scripts := wiring.NewQueuedWorkerScripts()
	s := p.withClient(t, scripts.Mock(&p.h), wire.CreateSessionRequest{}, rules)
	s.add(t, a.files)
	s.link(t, a.links)
	s.h.SeedProgress(t, t.Context(), s.session)
	scripts.Push("implementer",
		wire.ToolCall{ID: "read-1", Name: toolcontract.ToolCommand, Args: map[string]any{"command": "cat -n notes.txt"}},
		wire.ToolCall{ID: "program-1", Name: a.calls, Args: a.args},
		wiring.Delivery("complete-1", map[string]any{
			"leg_status": "partial", "summary": "Read the notes.",
			"objectives_met": []any{"Read the notes."}, "remaining_risk": []any{"No edit was requested."},
		}),
	)
	ctx := s.h.OwnerCtx(t, t.Context())
	sess, err := s.h.Store.Sessions.Get(ctx, s.session)
	testutil.FailErr(t, "load session", err)
	_, err = s.h.StartWorker(t, s.h.CoordinatorToolContext(t, ctx, sess, s.dir), wiring.TaskToolArgs("implementer", "Read the notes.", "notes.txt"))
	testutil.FailErr(t, "start the worker", err)
	jobs := s.column(t, `SELECT id FROM worker_jobs WHERE parent_session_id = ?`)
	if len(jobs) != 1 {
		t.Fatalf("workers' jobs = %v, want one", jobs)
	}
	_, err = s.h.Boards.Calls.Reserve(ctx, s.session, []string{"held.txt"}, jobs[0])
	testutil.FailErr(t, "reserve a path for the worker", err)
	// Pass an empty parentSessionID: inWorker only runs the worker job (without
	// a coordinator turn to answer decision_requests.insert), so waiting for
	// ParentSessionWorkerCycleIdle would spin forever on an asking worker.
	return ruledCall{s, func() error { return wiring.DrainPendingWorkerJobs(ctx, s.h, s.project, "") }}
}

// ruledAttempt is a call that the rules for its names judge, or no rule if it has
// none: the lasting name of its operation, and the released tools that the row
// stands for. title is what its card says.
type ruledAttempt struct {
	name, calls, title string
	names              []string
	row                recordRow
	args               map[string]any
	inWorker           bool
	// writesFiles says that the row changes files of the project.
	writesFiles bool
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
				name: op.ID, calls: toolcontract.ToolCommand, row: row, args: map[string]any{"command": recordsProgram(row.sql)},
				inWorker: op.Owner[0].Role == recordrelations.OwnerWorkerLeg, writesFiles: op.Effect == recordrelations.EffectWorkspace,
			}
			if op.Approval.Unjudged == "" {
				a.names, a.title = append([]string{op.ID}, op.ReleasedTools...), op.Approval.Title
			}
			attempts, tools = append(attempts, a), append(tools, op.ReleasedTools...)
		}
	}
	slices.Sort(tools)
	return attempts, slices.Compact(tools)
}

const recordCommits = `SELECT operation_id FROM record_commits WHERE session_id IN family AND tool_call_id = 'program-1'`

// written is what the attempt can change, as it is now. The end of a worker's
// job releases its paths, so after it only the commits tell what the call did.
func (c ruledCall) written(t *testing.T, a ruledAttempt, ended bool) []string {
	t.Helper()
	out := c.everywhere(t, recordCommits)
	if a.row.changes != "" && !(ended && a.row.changes == listsReserved) {
		out = append(out, c.everywhere(t, a.row.changes)...)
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

// Without a rule of a person, a row that changes no file of the project asks
// nothing at any posture: writing a record as SQL is no reason for a question.
func TestARowAsksOnlyToChangeFiles(t *testing.T) {
	p := newProgramHost(t)
	attempts, _ := ruledAttempts(t)
	for _, posture := range gate.AllPostures() {
		p.usePosture(t, posture)
		for _, a := range attempts {
			t.Run(string(posture)+"/"+a.name, func(t *testing.T) {
				c := p.attempt(t, a, "")
				was, asked := c.written(t, a, true), 0
				done := c.cards(t, func(card wire.CheckpointEvent) bool {
					asked++
					c.decline(t, card)
					return true
				})
				testutil.FailErr(t, "run", <-done)
				if asked > 1 || asked == 1 && !a.writesFiles {
					t.Errorf("the row asks %d times", asked)
				}
				if asked > 0 {
					return
				}
				got := c.result(t)
				switch written := !slices.Equal(c.written(t, a, true), was); {
				case a.row.refused.IsZero() && !written:
					t.Errorf("the row asked nothing and wrote nothing: %s", got)
				case !a.row.refused.IsZero() && (written || !strings.Contains(got, a.row.refused.String())):
					t.Errorf("the row was not refused with %s: %s", a.row.refused, got)
				}
			})
		}
	}
}
