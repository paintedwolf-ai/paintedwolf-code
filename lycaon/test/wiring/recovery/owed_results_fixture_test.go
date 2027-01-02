package recovery

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/scan"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	scannerfixture "github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// owedKind is the work whose finish a session is owed.
type owedKind string

const (
	owedWorker   owedKind = "worker"
	owedQuestion owedKind = "question"
	owedScan     owedKind = "scan"
	// owedWatch is a worker whose end the session also watches with a query.
	owedWatch owedKind = "watch"
)

// askedScan starts the scan of an owedScan session.
const askedScan = `sqlite3 "$db/records.db" "INSERT INTO scan_requests(categories, paths) VALUES (json_array('security'), json_array('main.go'))"`

// awaitedScan waits for the end of that scan.
const awaitedScan = `wait "$db/records.db" "SELECT id FROM tasks WHERE kind = 'scan' AND state = 'done'"`

// watchedEnd is the watch of a worker's end that an owedWatch session registers.
const watchedEnd = `subscribe "$db/records.db" "SELECT id FROM tasks WHERE kind = 'worker' AND state = 'done'"`

// owedState is what the session does while the work finishes.
type owedState string

const (
	owedIdle    owedState = "idle"
	owedBusy    owedState = "busy"
	owedWaiting owedState = "waiting"
)

// holdPoint holds callers until it opens; reached receives when the first arrives.
type holdPoint struct {
	opened, reached chan struct{}
	open, reach     sync.Once
}

func newHoldPoint() *holdPoint {
	return &holdPoint{opened: make(chan struct{}), reached: make(chan struct{}, 1)}
}

func (g *holdPoint) Open() { g.open.Do(func() { close(g.opened) }) }

func (g *holdPoint) pass(ctx context.Context) error {
	g.reach.Do(func() { g.reached <- struct{}{} })
	return g.hold(ctx)
}

// hold waits like pass, but does not report the arrival.
func (g *holdPoint) hold(ctx context.Context) error {
	select {
	case <-g.opened:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// owedModel plays a coordinator that starts one piece of work and then stops,
// keeps working or waits, and the worker that does it. It answers from the
// request alone, so a restarted process continues where the last one ended.
type owedModel struct {
	kind  owedKind
	state owedState
	// work holds the work back until the test lets it finish; turn holds a
	// busy session's turn open.
	work, turn *holdPoint
	// parts is how many rounds the worker still ends with a part.
	parts atomic.Int32
	// read is a call a busy session makes once its turn goes on.
	read *wire.ToolCall
	// refused receives what the host answered when it did not take the call
	// that starts the work.
	refused chan string
	// goal is what the worker is asked to do.
	goal string
}

func newOwedModel(kind owedKind, state owedState) *owedModel {
	return &owedModel{kind: kind, state: state, work: newHoldPoint(), turn: newHoldPoint(), refused: make(chan string, 1), goal: "Read main.go."}
}

func (m *owedModel) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	if len(req.Tools) == 0 {
		return &modelcall.Completion{Content: "Chat."}, nil
	}
	if workercontext.Job(ctx) != "" {
		return m.worker(ctx, req)
	}
	start := wiring.WorkerStart("start-1", wiring.TaskToolArgs("path-explorer", m.goal))
	if m.kind == owedScan {
		start.Args = map[string]any{"command": askedScan}
	}
	m.reportRefusal(req.Messages)
	switch {
	case !calledAs(req.Messages, "start-1"):
		return &modelcall.Completion{ToolCalls: []wire.ToolCall{start}}, nil
	case m.kind == owedWatch && !calledAs(req.Messages, "watch-1"):
		return toolCall("watch-1", "command", map[string]any{"command": watchedEnd}), nil
	case m.state == owedBusy:
		if err := m.turn.pass(ctx); err != nil {
			return nil, err
		}
		if m.read != nil && !calledAs(req.Messages, m.read.ID) {
			return &modelcall.Completion{ToolCalls: []wire.ToolCall{*m.read}}, nil
		}
	case m.state == owedWaiting && !calledAs(req.Messages, "wait-1"):
		if m.kind == owedScan {
			return toolCall("wait-1", "command", map[string]any{"command": awaitedScan}), nil
		}
		return toolCall("wait-1", "command", wiring.WaitForWorkers()), nil
	}
	if asked, tries := unansweredQuestion(req.Messages); asked {
		return toolCall(fmt.Sprintf("answer-%d", tries), "command", map[string]any{"command": `sqlite3 "$db/records.db" "INSERT INTO decision_answers(request_id, answer) SELECT request_id, '1' FROM decision_requests WHERE state = 'waiting'"`}), nil
	}
	// The turn that was shown the finish uses a tool before it answers, so it
	// can also end between the two.
	if shownFinish(req.Messages) && m.kind != owedWatch && !calledAs(req.Messages, "look-1") {
		return toolCall("look-1", "command", map[string]any{"command": "cat main.go"}), nil
	}
	return &modelcall.Completion{Content: "Noted."}, nil
}

func (m *owedModel) reportRefusal(messages []wire.Message) {
	for _, msg := range messages {
		if result := msg.ToolResult; result != nil && result.ToolCallID == "start-1" && result.Outcome != wire.ToolResultOutcomeCompleted {
			select {
			case m.refused <- fmt.Sprintf("%s %v: %s", result.Outcome, result.Codes, msg.Content):
			default:
			}
		}
	}
}

// calledAs reports whether the session made the call with this ID.
func calledAs(messages []wire.Message, id string) bool {
	return slices.ContainsFunc(messages, func(msg wire.Message) bool {
		return slices.ContainsFunc(msg.ToolCalls, func(call wire.ToolCall) bool { return call.ID == id })
	})
}

func shownFinish(messages []wire.Message) bool {
	return calledAs(messages, "wait-1") || slices.ContainsFunc(messages, func(msg wire.Message) bool {
		return slices.Contains(owedSignals, msg.HostSignalID) || msg.HostSignalID == anchor.LoopWake.String()
	})
}

// unansweredQuestion reports whether the worker still waits for its answer, and
// how often the session has tried. A process can end after the call and before
// its result, so only a result settles the question.
func unansweredQuestion(messages []wire.Message) (asked bool, tries int) {
	for _, msg := range messages {
		if msg.Role == wire.MessageRoleTool {
			if msg.ToolResult != nil && strings.HasPrefix(msg.ToolResult.ToolCallID, "answer-") && msg.ToolResult.Outcome == wire.ToolResultOutcomeCompleted {
				return false, tries
			}
			continue
		}
		asked = asked || msg.Role == wire.MessageRoleUser && strings.Contains(msg.Content, `state="needs_decision"`)
		for _, call := range msg.ToolCalls {
			if strings.HasPrefix(call.ID, "answer-") {
				tries++
			}
		}
	}
	return asked, tries
}

func (m *owedModel) worker(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	if err := m.work.pass(ctx); err != nil {
		return nil, err
	}
	// A scout's report is accepted only once it has read something. A process can
	// end during the read, and the refused report then says to read again.
	if !calledTool(req.Messages, "command") || lastResultCode(req.Messages) == policycode.WorkerScoutNoSurveyEvidence.String() {
		return toolCall(uuid.NewString(), "command", map[string]any{"command": "cat main.go"}), nil
	}
	// A process can end before it stored the question, so only an answer ends
	// the asking.
	if m.kind == owedQuestion && !slices.ContainsFunc(req.Messages, answersWorker) {
		return toolCall(uuid.NewString(), "command", map[string]any{"command": `sqlite3 "$db/records.db" "INSERT INTO decision_requests(question, options) VALUES ('Which file?', json_array('main.go', 'none'))"`}), nil
	}
	if m.parts.Add(-1) >= 0 {
		return owedReport("partial", "Read half of main.go.", "The other half is unread."), nil
	}
	return owedReport("complete", "Read main.go."), nil
}

func lastResultCode(messages []wire.Message) string {
	for _, msg := range slices.Backward(messages) {
		if msg.ToolResult != nil {
			return msg.ToolResult.PrimaryCode()
		}
	}
	return ""
}

func answersWorker(msg wire.Message) bool {
	_, answered := worker.DecisionAnswerFromMessage(msg)
	return answered
}

func (m *owedModel) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	return streamed(m.Complete(ctx, req))
}

// streamed sends a completion as one chunk.
func streamed(out *modelcall.Completion, err error) (<-chan modelcall.StreamChunk, error) {
	if err != nil {
		return nil, err
	}
	chunks := make(chan modelcall.StreamChunk, 1)
	chunks <- modelcall.StreamChunk{Content: out.Content, ToolCalls: out.ToolCalls, Done: true}
	close(chunks)
	return chunks, nil
}

func toolCall(id, tool string, args map[string]any) *modelcall.Completion {
	return &modelcall.Completion{ToolCalls: []wire.ToolCall{{ID: id, Name: tool, Args: args}}}
}

// owedReport ends a round the way a worker does, so the finish that is owed is
// its report and not a failed round.
func owedReport(status, brief string, risks ...any) *modelcall.Completion {
	return &modelcall.Completion{ToolCalls: []wire.ToolCall{wiring.Delivery(uuid.NewString(), map[string]any{
		"leg_status": status, "summary": brief, "objectives_met": []any{brief}, "remaining_risk": append([]any{}, risks...),
	})}}
}

func calledTool(messages []wire.Message, tool string) bool {
	return slices.ContainsFunc(messages, func(msg wire.Message) bool {
		return slices.ContainsFunc(msg.ToolCalls, func(call wire.ToolCall) bool { return call.Name == tool })
	})
}

// gatedScanner finds nothing, once its gate opens. The host also scans by
// itself, so an arrival here does not say that the requested work has started.
type gatedScanner struct {
	*scannerfixture.MockScanner
	gate *holdPoint
}

func (s gatedScanner) Run(ctx context.Context, req scan.ScanRequest) (*scanoutput.Result, error) {
	if err := s.gate.hold(ctx); err != nil {
		return nil, err
	}
	return s.MockScanner.Run(ctx, req)
}

func (m *owedModel) options(more ...wiring.Option) []wiring.Option {
	scanner := gatedScanner{MockScanner: &scannerfixture.MockScanner{Result: &scanoutput.Result{}}, gate: m.work}
	return append([]wiring.Option{wiring.WithLLMClient(m), wiring.WithScanner(scanner)}, more...)
}

// startOwedWork runs a session until its work is about to finish and the
// session is in the model's state.
func startOwedWork(t *testing.T, h *wiring.Harness, m *owedModel) string {
	t.Helper()
	project := h.ProjectDir(t, "project")
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(project, "main.go"), []byte("package main\n"), 0o600))
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, project)
	testutil.FailErr(t, "create session", err)
	ctx := h.OwnerCtx(t, context.WithoutCancel(t.Context()))
	h.SeedProgress(t, ctx, sess.ID)
	ended := make(chan error, 1)
	go func() {
		// The turn's end is read from the store.
		_, err := h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "Read main.go.")
		ended <- err
	}()
	waitForWork(t, h, m, ended)
	switch m.state {
	case owedIdle:
		waitForTurnEnd(t, h, sess.ID)
	case owedBusy:
		testutil.Receive(t, "the session's turn is open", m.turn.reached)
	case owedWaiting:
		testutil.WaitFor(t, "the session waits", func() bool {
			return h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Waits.IsSleeping(sess.ID)
		})
	}
	return sess.ID
}

// waitForWork waits until the host has started the requested work, which its
// gate then holds. It ends the test when the host refused to start it: a busy
// turn would stay open.
func waitForWork(t *testing.T, h *wiring.Harness, m *owedModel, ended <-chan error) {
	t.Helper()
	testutil.WaitFor(t, "the requested work has started", func() bool {
		select {
		case refusal := <-m.refused:
			m.turn.Open()
			t.Fatalf("the host did not start the work: %s", refusal)
		case err := <-ended:
			testutil.FailErr(t, "prompt before the work has started", err)
			ended = nil
			if len(m.refused) == 0 && !requestedWork(t, h) {
				t.Fatal("the turn ended without starting any work")
			}
		default:
		}
		if m.kind == owedScan {
			return requestedWork(t, h)
		}
		select {
		case <-m.work.reached:
			return true
		default:
			return false
		}
	})
}

func requestedWork(t *testing.T, h *wiring.Harness) (started bool) {
	t.Helper()
	testutil.FailErr(t, "read the requested work", h.DB.QueryRowContext(t.Context(),
		`SELECT EXISTS (SELECT 1 FROM worker_jobs) OR EXISTS (SELECT 1 FROM code_scans WHERE "trigger" = ?)`,
		string(wire.ScanTriggerScanPack)).Scan(&started))
	return started
}

// waitForTurnEnd reads the session's turn: a session can stay busy while its
// worker runs.
func waitForTurnEnd(t *testing.T, h *wiring.Harness, sessionID string) {
	t.Helper()
	loop := h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop()
	testutil.WaitFor(t, "the session's turn has ended", func() bool {
		var open bool
		testutil.FailErr(t, "read open turns", h.DB.QueryRowContext(t.Context(),
			`SELECT EXISTS (SELECT 1 FROM turns WHERE session_id = ? AND status = 'running')`, sessionID).Scan(&open))
		return !open && !loop.Admission.PromptExecutionActive(sessionID) && !loop.Turns.Active(sessionID)
	})
}

func owedCounts(t *testing.T, h *wiring.Harness, sessionID string) (all, open int) {
	t.Helper()
	testutil.FailErr(t, "count owed results", h.DB.QueryRowContext(t.Context(),
		`SELECT count(*), count(*) FILTER (WHERE closed_at IS NULL) FROM owed_results WHERE session_id = ?`, sessionID).Scan(&all, &open))
	return all, open
}

// last is the result the kind of work ends with: an answered question leads to
// the worker's result.
func (k owedKind) last() owedresults.Kind {
	switch k {
	case owedScan:
		return owedresults.KindScan
	case owedWatch:
		return owedresults.KindWatchFire
	}
	return owedresults.KindWorkerResult
}

func owedRowExists(t *testing.T, h *wiring.Harness, sessionID string, kind owedresults.Kind) bool {
	t.Helper()
	var found bool
	testutil.FailErr(t, "look for an owed result", h.DB.QueryRowContext(t.Context(),
		`SELECT EXISTS (SELECT 1 FROM owed_results WHERE session_id = ? AND kind = ?)`, sessionID, kind).Scan(&found))
	return found
}

// waitForOwedShown waits until every turn that shows a finish has ended. A row
// closes when its turn opens, and a restart runs an interrupted turn again.
func waitForOwedShown(t *testing.T, h *wiring.Harness, sessionID string, last owedresults.Kind) {
	t.Helper()
	testutil.WaitFor(t, "the session is shown what it is owed", func() bool {
		requireNoFailedTurn(t, h, sessionID)
		requireTurnsToRun(t, h, sessionID)
		var waiting int
		testutil.FailErr(t, "count the turns still to run", h.DB.QueryRowContext(t.Context(),
			`SELECT count(*) FROM turns WHERE session_id = ? AND status = 'recovering'`, sessionID).Scan(&waiting))
		_, open := owedCounts(t, h, sessionID)
		return waiting == 0 && open == 0 && owedRowExists(t, h, sessionID, last) && wiring.SessionQuiescent(t.Context(), h, sessionID)
	})
}

// requireNoFailedTurn ends a wait that a failed turn can no longer satisfy.
func requireNoFailedTurn(t *testing.T, h *wiring.Harness, sessionID string) {
	t.Helper()
	var failure string
	err := h.DB.QueryRowContext(t.Context(),
		`SELECT coalesce(error, '') FROM turns WHERE session_id = ? AND status = 'failed'`, sessionID).Scan(&failure)
	if errors.Is(err, sql.ErrNoRows) {
		return
	}
	testutil.FailErr(t, "read the failed turns", err)
	t.Fatalf("a turn failed: %s", failure)
}

// requireTurnsToRun ends a wait that nothing will satisfy: a turn waits to run
// again while no work is under way and nothing is owed that could start one.
// Work that was just ending may still start it, so the host first comes to rest.
func requireTurnsToRun(t *testing.T, h *wiring.Harness, sessionID string) {
	t.Helper()
	stuck := func() string {
		var turn string
		testutil.FailErr(t, "look for a turn that waits", h.DB.QueryRowContext(t.Context(),
			`SELECT coalesce(min(origin || ' turn ' || id), '') FROM turns
			 WHERE session_id = ? AND status = 'recovering'
			   AND NOT EXISTS (SELECT 1 FROM worker_jobs WHERE status IN ('pending', 'running', 'waiting'))
			   AND NOT EXISTS (SELECT 1 FROM code_scans WHERE completed_at IS NULL)
			   AND NOT EXISTS (SELECT 1 FROM owed_results WHERE closed_at IS NULL)`, sessionID).Scan(&turn))
		return turn
	}
	if stuck() == "" {
		return
	}
	testutil.FailErr(t, "let the host come to rest", h.Server.WaitForBackground(t.Context()))
	if turn := stuck(); turn != "" {
		var asking int
		testutil.FailErr(t, "count open questions", h.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM worker_decisions`).Scan(&asking))
		t.Fatalf("the %s waits to run again and nothing will start it, %d workers wait for an answer", turn, asking)
	}
}

// owedBeforeStart names the finishes that only the start of the host asks for:
// each is owed, starts a turn, and its work was delivered by an earlier process.
// The start has asked for them when it returns. For any other finish the work
// that is still to be delivered asks.
func owedBeforeStart(t *testing.T, h *wiring.Harness, sessionID string) []string {
	t.Helper()
	return openOwed(t, h, sessionID, `AND starts_turn = 1 AND (kind = 'scan' OR EXISTS (
		SELECT 1 FROM worker_current_outcomes o WHERE o.worker_job_id = owed_results.source_id AND o.delivered_at IS NOT NULL))`)
}

func openAmong(t *testing.T, h *wiring.Harness, sessionID string, names []string) []string {
	t.Helper()
	return slices.DeleteFunc(openOwed(t, h, sessionID, ""), func(name string) bool { return !slices.Contains(names, name) })
}

func openOwed(t *testing.T, h *wiring.Harness, sessionID, filter string) []string {
	t.Helper()
	var names string
	testutil.FailErr(t, "name what is still owed", h.DB.QueryRowContext(t.Context(),
		`SELECT coalesce(group_concat(kind || ' ' || source_id || ' ' || attempt, char(10)), '') FROM owed_results
		 WHERE session_id = ? AND closed_at IS NULL `+filter, sessionID).Scan(&names))
	if names == "" {
		return nil
	}
	return strings.Split(names, "\n")
}

// continueOwed waits until a restarted session was shown what it is owed. A
// person's turn that ended before the model answered waits for the person, and
// so does everything after it; the person then goes on.
func continueOwed(t *testing.T, h *wiring.Harness, sessionID string, last owedresults.Kind, left []string) {
	t.Helper()
	var stopped int
	shown := func() bool {
		all, open := owedCounts(t, h, sessionID)
		testutil.FailErr(t, "read the last turn", h.DB.QueryRowContext(t.Context(),
			`SELECT count(*) FROM session_turn_heads head JOIN turns turn ON turn.id = head.turn_id
			 WHERE head.session_id = ? AND turn.origin = 'user' AND turn.status = 'interrupted'`, sessionID).Scan(&stopped))
		return all > 0 && stopped > 0 || open == 0 && owedRowExists(t, h, sessionID, last)
	}
	testutil.WaitFor(t, "the session is shown what it is owed or waits for the person", func() bool {
		requireNoFailedTurn(t, h, sessionID)
		requireTurnsToRun(t, h, sessionID)
		if shown() {
			return true
		}
		if len(openAmong(t, h, sessionID, left)) == 0 {
			return false
		}
		testutil.FailErr(t, "let the host come to rest", h.Server.WaitForBackground(t.Context()))
		if shown() {
			return true
		}
		if lost := openAmong(t, h, sessionID, left); len(lost) != 0 {
			t.Fatalf("the restarted host is at rest and nothing will show the session %v", lost)
		}
		return false
	})
	if stopped > 0 {
		_, err := h.Sessions.Manager.Submissions.Prompt(h.OwnerCtx(t, t.Context()), sessionID, "Go on.")
		testutil.FailErr(t, "go on", err)
	}
	waitForOwedShown(t, h, sessionID, last)
}

var owedSignals = []string{anchor.WorkerTaskFinished.String(), anchor.LegFinished.String(), anchor.ScanFinished.String()}

// endedWell names the jobs whose worker reported their end itself and the scans
// that ran to theirs. A scan does not run again after a kill, so one the kill
// cut off ends when its lease runs out.
func endedWell(t *testing.T, dump storeDump, killed bool) map[string]bool {
	t.Helper()
	ended := map[string]bool{}
	for _, row := range rowsOf(t, dump, "worker_results") {
		var result wire.WorkerResult
		if raw, _ := row["result_json"].(string); raw != "" {
			testutil.FailErr(t, "decode worker result", json.Unmarshal([]byte(raw), &result))
		}
		ended[row["worker_job_id"].(string)] = row["status"] == "complete" && result.Provenance == wire.WorkerResultProvenanceCompleteLeg
	}
	cutOff := map[any]bool{}
	for _, row := range rowsOf(t, dump, "scan_run_facts") {
		cutOff[row["scan_id"]] = killed && row["failure_code"] == "SCAN_LEASE_EXPIRED"
	}
	for _, row := range rowsOf(t, dump, "code_scans") {
		ended[row["id"].(string)] = row["status"] == "complete" || row["status"] == "failed" && cutOff[row["id"]]
	}
	return ended
}

// workerAsked reports whether the worker's question was stored. The log keeps
// it after the answer; what the session is owed for it can be gone by then.
func workerAsked(t *testing.T, dump storeDump) bool {
	t.Helper()
	return slices.ContainsFunc(rowsOf(t, dump, "worker_decision_log"), func(row map[string]any) bool {
		return row["transition"] == string(questionledgers.DecisionOpened)
	})
}

// checkFireShownOnce holds a store to the rule that the worker's one end fired
// the watch once, and that a message told the session so.
func checkFireShownOnce(t *testing.T, dump storeDump, sessionID string) {
	t.Helper()
	closed := map[any]any{}
	for _, row := range rowsOf(t, dump, "owed_results") {
		if row["session_id"] == sessionID && row["kind"] == string(owedresults.KindWatchFire) {
			closed[row["source_id"]] = row["closed_ref"]
		}
	}
	fires := rowsOf(t, dump, "watch_query_deliveries")
	if len(fires) != 1 || len(closed) != 1 {
		t.Errorf("one end fired the watch %d times and %d fires were owed", len(fires), len(closed))
	}
	for _, fire := range fires {
		// The message names the watch; the rows stay unread for a later wait.
		if closed[fire["presentation_id"]] == nil || fire["shown_ref"] != nil {
			t.Errorf("fire %v was told by %v and read by %v", fire["presentation_id"], closed[fire["presentation_id"]], fire["shown_ref"])
		}
	}
}

// checkOwedShownOnce holds a store to the rule that each finish reached the
// session in one message, and that the model answered after it. The messages
// are counted without reading what the rows say about them. The work must have
// ended as its kind says: a report the host refused also leaves a finish, but
// not the one under test.
func checkOwedShownOnce(t *testing.T, dump storeDump, sessionID string, work owedKind, killed bool) {
	t.Helper()
	checkCallsHaveResults(t, dump)
	ended := endedWell(t, dump, killed)
	if work == owedQuestion && !workerAsked(t, dump) {
		t.Error("the worker never asked its question")
	}
	finishOwed := false
	order := map[string]float64{}
	for _, entry := range rowsOf(t, dump, "session_entries") {
		order[entry["id"].(string)] = entry["ord"].(float64)
	}
	owed := map[string]string{}
	for _, row := range rowsOf(t, dump, "owed_results") {
		if row["session_id"] != sessionID {
			continue
		}
		ref, _ := row["closed_ref"].(string)
		if ref == "" {
			t.Errorf("%v %v was never shown", row["kind"], row["source_id"])
		}
		kind, source := row["kind"].(string), row["source_id"].(string)
		finishOwed = finishOwed || kind == string(work.last())
		if kind != string(owedresults.KindWorkerQuestion) && kind != string(owedresults.KindWatchFire) && !ended[source] {
			t.Errorf("%s %s did not end with its own result", kind, source)
		}
		owed[fmt.Sprintf("%s/%s/%v", row["source_id"], row["kind"], row["attempt"])] = ref
	}
	if !finishOwed {
		t.Fatalf("the session was never owed a %s", work.last())
	}
	if work == owedWatch {
		checkFireShownOnce(t, dump, sessionID)
	}
	refs := slices.Collect(maps.Values(owed))
	var shown int
	var lastShown, lastAnswer float64
	for _, msg := range rowsOf(t, dump, "messages") {
		if msg["session_id"] != sessionID {
			continue
		}
		at := order[msg["entry_id"].(string)]
		if msg["role"] == string(wire.MessageRoleAssistant) {
			lastAnswer = max(lastAnswer, at)
			continue
		}
		signal, content := msg["host_signal_id"].(string), msg["content"].(string)
		reports := slices.Contains(owedSignals, signal)
		if signal == anchor.LoopWake.String() {
			for key := range owed {
				id, _, _ := strings.Cut(key, "/")
				reports = reports || strings.Contains(content, id)
			}
		}
		// One message can show the worker's end and the fire of its watch.
		if work == owedWatch {
			reports = slices.Contains(refs, msg["id"].(string))
		}
		if reports {
			shown++
			lastShown = max(lastShown, at)
		}
	}
	if work == owedWatch {
		slices.Sort(refs)
		owedMessages := len(slices.Compact(refs))
		if shown != owedMessages {
			t.Errorf("%d of the %d messages that showed a finish are stored: %v", shown, owedMessages, owed)
		}
	} else if shown != len(owed) {
		t.Errorf("%d messages report %d finishes: %v", shown, len(owed), owed)
	}
	if lastAnswer <= lastShown {
		t.Errorf("no answer follows the report at %v (last answer %v)", lastShown, lastAnswer)
	}
	for _, turn := range rowsOf(t, dump, "turns") {
		// The person already went on from a turn of theirs that was interrupted.
		if turn["session_id"] == sessionID && turn["status"] != "complete" && (turn["origin"] != "user" || turn["status"] != "interrupted") {
			t.Errorf("turn %v is %v", turn["id"], turn["status"])
		}
	}
}
