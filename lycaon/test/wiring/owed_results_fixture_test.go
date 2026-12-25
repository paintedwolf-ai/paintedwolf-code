package wiring

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/scan"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	scannerfixture "github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// owedKind is the work whose finish a session is owed.
type owedKind string

const (
	owedWorker   owedKind = "worker"
	owedQuestion owedKind = "question"
	owedScan     owedKind = "scan"
	owedCommand  owedKind = "command"
)

// owedCommandLine runs until the test lets it finish, and gives up by itself in
// case its test is gone.
const owedCommandLine = `external -- /bin/sh -c 'n=0; until [ -e finish ] || [ $n -ge 1200 ]; do n=$((n+1)); sleep 0.05; done' &`

// finishWork lets the work end; a command looks for a file in the project.
func (m *owedModel) finishWork(t *testing.T, h *Harness) {
	t.Helper()
	m.work.Open()
	if m.kind != owedCommand {
		return
	}
	testutil.FailErr(t, "let the command finish", os.WriteFile(filepath.Join(h.ProjectDir(t, "project"), "finish"), nil, 0o600))
}

var startedCommand = regexp.MustCompile(`"background_jobs":\[\{"handle":"([^"]+)"`)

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
}

func newOwedModel(kind owedKind, state owedState) *owedModel {
	return &owedModel{kind: kind, state: state, work: newHoldPoint(), turn: newHoldPoint()}
}

func (m *owedModel) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	if len(req.Tools) == 0 {
		return &modelcall.Completion{Content: "Chat."}, nil
	}
	if workercontext.Job(ctx) != "" {
		return m.worker(ctx, req)
	}
	starts := "task"
	args := TaskToolArgs("path-explorer", "Read main.go.")
	if m.kind == owedScan {
		starts, args = "scan_pack", map[string]any{"categories": []any{"security"}, "paths": []any{"main.go"}}
	}
	if m.kind == owedCommand {
		starts, args = "command", map[string]any{"command": owedCommandLine}
	}
	if !calledTool(req.Messages, starts) {
		return owedCall("start-1", starts, args), nil
	}
	if m.kind == owedCommand {
		m.work.reach.Do(func() { m.work.reached <- struct{}{} })
	}
	switch {
	case m.state == owedBusy:
		if err := m.turn.pass(ctx); err != nil {
			return nil, err
		}
	case m.state == owedWaiting && !calledTool(req.Messages, "wait"):
		condition := map[string]any{"kind": "all_workers_idle"}
		switch m.kind {
		case owedScan:
			condition["kind"] = "scan_done"
		case owedCommand:
			handle, err := startedCommandHandle(req.Messages)
			if err != nil {
				return nil, err
			}
			condition = map[string]any{"kind": "process_done", "handles": []any{handle}}
		}
		return owedCall("wait-1", "wait", map[string]any{"conditions": []any{condition}}), nil
	}
	if asked, tries := unansweredQuestion(req.Messages); asked {
		return owedCall(fmt.Sprintf("answer-%d", tries), "answer_decision", map[string]any{"worker": "path-explorer-1", "answer": "1"}), nil
	}
	// The turn that was shown the finish uses a tool before it answers, so it
	// can also end between the two.
	if shownFinish(req.Messages) && !calledTool(req.Messages, "command") {
		return owedCall("look-1", "command", map[string]any{"command": "cat main.go"}), nil
	}
	return &modelcall.Completion{Content: "Noted."}, nil
}

func shownFinish(messages []wire.Message) bool {
	return calledTool(messages, "wait") || slices.ContainsFunc(messages, func(msg wire.Message) bool {
		return slices.Contains(owedSignals, msg.HostSignalID) || msg.HostSignalID == anchor.LoopWake.String()
	})
}

// unansweredQuestion reports whether the worker still waits for its answer, and
// how often the session has tried. A process can end after the call and before
// its result, so only a result settles the question. A refusal says that the
// worker already has its answer.
func unansweredQuestion(messages []wire.Message) (asked bool, tries int) {
	for _, msg := range messages {
		if msg.Role == wire.MessageRoleTool {
			if strings.Contains(msg.Content, `"status":"resumed"`) || strings.Contains(msg.Content, "Rejected: **`answer_decision`**") {
				return false, tries
			}
			continue
		}
		asked = asked || msg.Role == wire.MessageRoleUser && strings.Contains(msg.Content, `state="needs_decision"`)
		for _, call := range msg.ToolCalls {
			if call.Name == "answer_decision" {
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
	if m.kind == owedQuestion && !calledTool(req.Messages, "request_decision") {
		return owedCall("ask-1", "request_decision", map[string]any{"question": "Which file?", "options": []any{"main.go", "none"}}), nil
	}
	if m.parts.Add(-1) >= 0 {
		return &modelcall.Completion{Content: MockWorkerCompletionJSON("partial", "Read half of main.go.", []string{"main.go half read"})}, nil
	}
	return &modelcall.Completion{Content: MockWorkerCompletionJSON("complete", "Read main.go.", []string{"main.go read"})}, nil
}

func (m *owedModel) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	out, err := m.Complete(ctx, req)
	if err != nil {
		return nil, err
	}
	chunks := make(chan modelcall.StreamChunk, 1)
	chunks <- modelcall.StreamChunk{Content: out.Content, ToolCalls: out.ToolCalls, Done: true}
	close(chunks)
	return chunks, nil
}

func owedCall(id, tool string, args map[string]any) *modelcall.Completion {
	return &modelcall.Completion{ToolCalls: []wire.ToolCall{{ID: id, Name: tool, Args: args}}}
}

func startedCommandHandle(messages []wire.Message) (string, error) {
	for _, msg := range messages {
		if found := startedCommand.FindStringSubmatch(msg.Content); found != nil {
			return found[1], nil
		}
	}
	return "", errors.New("no result names the started command")
}

func calledTool(messages []wire.Message, tool string) bool {
	return slices.ContainsFunc(messages, func(msg wire.Message) bool {
		return slices.ContainsFunc(msg.ToolCalls, func(call wire.ToolCall) bool { return call.Name == tool })
	})
}

// gatedScanner finds nothing, once its gate opens.
type gatedScanner struct {
	*scannerfixture.MockScanner
	gate *holdPoint
}

func (s gatedScanner) Run(ctx context.Context, req scan.ScanRequest) (*scanoutput.Result, error) {
	if err := s.gate.pass(ctx); err != nil {
		return nil, err
	}
	return s.MockScanner.Run(ctx, req)
}

func (m *owedModel) options(more ...Option) []Option {
	scanner := gatedScanner{MockScanner: &scannerfixture.MockScanner{Result: &scanoutput.Result{}}, gate: m.work}
	return append([]Option{WithLLMClient(m), withScanner(scanner)}, more...)
}

// startOwedWork runs a session until its work is about to finish and the
// session is in the model's state.
func startOwedWork(t *testing.T, h *Harness, m *owedModel) string {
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
	select {
	case <-m.work.reached:
	case err := <-ended:
		testutil.FailErr(t, "prompt before the work reaches its gate", err)
		var started int
		testutil.FailErr(t, "count started work", h.DB.QueryRowContext(t.Context(),
			`SELECT (SELECT count(*) FROM worker_jobs) + (SELECT count(*) FROM code_scans)`).Scan(&started))
		if started == 0 {
			t.Fatal("the turn ended without starting any work")
		}
		testutil.Receive(t, "the work reaches its gate", m.work.reached)
	}
	switch m.state {
	case owedIdle:
		// A session can stay busy while its worker runs, so its turn is read.
		loop := h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop()
		testutil.WaitFor(t, "the session's turn has ended", func() bool {
			var open bool
			testutil.FailErr(t, "read open turns", h.DB.QueryRowContext(t.Context(),
				`SELECT EXISTS (SELECT 1 FROM turns WHERE session_id = ? AND status = 'running')`, sess.ID).Scan(&open))
			return !open && !loop.Admission.PromptExecutionActive(sess.ID) && !loop.Turns.Active(sess.ID)
		})
	case owedBusy:
		testutil.Receive(t, "the session's turn is open", m.turn.reached)
	case owedWaiting:
		testutil.WaitFor(t, "the session waits", func() bool {
			return h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Waits.IsSleeping(sess.ID)
		})
	}
	return sess.ID
}

func owedCounts(t *testing.T, h *Harness, sessionID string) (all, open int) {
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
	case owedCommand:
		return owedresults.KindProcess
	case owedWorker, owedQuestion:
	}
	return owedresults.KindWorkerResult
}

func owedRowExists(t *testing.T, h *Harness, sessionID string, kind owedresults.Kind) bool {
	t.Helper()
	var found bool
	testutil.FailErr(t, "look for an owed result", h.DB.QueryRowContext(t.Context(),
		`SELECT EXISTS (SELECT 1 FROM owed_results WHERE session_id = ? AND kind = ?)`, sessionID, kind).Scan(&found))
	return found
}

func waitForOwedShown(t *testing.T, h *Harness, sessionID string, last owedresults.Kind) {
	t.Helper()
	testutil.WaitFor(t, "the session is shown what it is owed", func() bool {
		requireNoFailedTurn(t, h, sessionID)
		_, open := owedCounts(t, h, sessionID)
		return open == 0 && owedRowExists(t, h, sessionID, last) && sessionQuiescent(t.Context(), h, sessionID)
	})
}

// requireNoFailedTurn ends a wait that a failed turn can no longer satisfy.
func requireNoFailedTurn(t *testing.T, h *Harness, sessionID string) {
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

// continueOwed waits until the session was shown what it is owed. A person's
// turn that ended before the model answered waits for the person, and so does
// everything after it and the end of a command; the person then goes on.
func continueOwed(t *testing.T, h *Harness, sessionID string, last owedresults.Kind) {
	t.Helper()
	var stopped int
	testutil.WaitFor(t, "the session is shown what it is owed or waits for the person", func() bool {
		requireNoFailedTurn(t, h, sessionID)
		all, open := owedCounts(t, h, sessionID)
		testutil.FailErr(t, "read the last turn", h.DB.QueryRowContext(t.Context(),
			`SELECT count(*) FROM session_turn_heads head JOIN turns turn ON turn.id = head.turn_id
			 WHERE head.session_id = ? AND turn.origin = 'user' AND turn.status = 'interrupted'`, sessionID).Scan(&stopped))
		var ended int
		testutil.FailErr(t, "count ended commands", h.DB.QueryRowContext(t.Context(),
			`SELECT count(*) FROM owed_results WHERE session_id = ? AND kind = 'process' AND closed_at IS NULL`, sessionID).Scan(&ended))
		stopped += ended
		return all > 0 && stopped > 0 || open == 0 && owedRowExists(t, h, sessionID, last)
	})
	if stopped > 0 {
		_, err := h.Sessions.Manager.Submissions.Prompt(h.OwnerCtx(t, t.Context()), sessionID, "Go on.")
		testutil.FailErr(t, "go on", err)
	}
	waitForOwedShown(t, h, sessionID, last)
}

var owedSignals = []string{anchor.WorkerTaskFinished.String(), anchor.LegFinished.String(), anchor.ScanFinished.String(), anchor.ProcessFinished.String()}

// checkOwedShownOnce holds a store to the rule that each finish reached the
// session in one message, and that the model answered after it. The messages
// are counted without reading what the rows say about them.
func checkOwedShownOnce(t *testing.T, dump storeDump, sessionID string) {
	t.Helper()
	order := map[string]float64{}
	for _, entry := range rowsOf(t, dump, "session_entries") {
		order[entry["id"].(string)] = entry["ord"].(float64)
	}
	owed, inResult := map[string]string{}, 0
	for _, row := range rowsOf(t, dump, "owed_results") {
		if row["session_id"] != sessionID {
			continue
		}
		ref, _ := row["closed_ref"].(string)
		if ref == "" {
			t.Errorf("%v %v was never shown", row["kind"], row["source_id"])
		}
		if by := row["closed_by"]; row["kind"] == string(owedresults.KindProcess) && by != string(owedresults.ClosedByOpening) && by != string(owedresults.ClosedByWait) {
			inResult++ // A tool result or a request's own block showed it.
			continue
		}
		owed[fmt.Sprintf("%s/%s/%v", row["source_id"], row["kind"], row["attempt"])] = ref
	}
	if len(owed)+inResult == 0 {
		t.Fatal("the session was owed nothing")
	}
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
		if reports {
			shown++
			lastShown = max(lastShown, at)
		}
	}
	if shown != len(owed) {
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
