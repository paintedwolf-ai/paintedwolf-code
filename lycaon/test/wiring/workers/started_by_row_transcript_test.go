package workers

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// A command can start several workers. When they end, its call still has the one
// result that it returned, each worker has its own card, and the model's history
// names no tool that no chat offers.
func TestWorkersStartedByOneCommandLeaveItsCallWithOneResult(t *testing.T) {
	f := newWorkerFlow(t, "started-by-row")
	f.seed("main.go", "package main\n")
	row := func(name string) string {
		return `INSERT INTO workers(name, agent_type, brief, scope) VALUES ('` + name + `', 'path-explorer', '{\"goal\":\"Read main\",\"done_when\":[\"Main is read\"]}', '{\"mode\":\"read\"}'); `
	}
	for range 2 {
		f.scripts.Push("path-explorer", reads("main.go"), delivers("complete", "Read main"))
	}
	call := commandCall(uuid.NewString(), `sqlite3 "$db/records.db" "BEGIN; `+row("first")+row("second")+`COMMIT"`)
	f.coordinatorCalls(call)
	f.drain()

	messages, err := f.h.Store.Transcript.GetMessages(f.ctx, f.sess.ID)
	testutil.FailErr(t, "load transcript", err)
	var started []api.WorkerDispatch
	results, ended, carded := map[string]int{}, map[string]bool{}, map[string]bool{}
	for _, msg := range messages {
		if result := msg.ToolResult; result != nil {
			results[result.ToolCallID]++
			if result.ToolCallID == call.ID {
				started = result.StartedWorkers()
			} else if result.Dispatch != nil {
				carded[result.Dispatch.WorkerID] = true
			}
		}
		if msg.WorkerSummary != nil {
			ended[msg.WorkerSummary.WorkerID] = true
		}
		if msg.Kind.ExcludedFromModelHistory() {
			continue
		}
		for _, made := range msg.ToolCalls {
			if made.Name != toolcontract.ToolCommand {
				t.Errorf("the model's history has a call to %s", made.Name)
			}
		}
	}
	for id, n := range results {
		if n != 1 {
			t.Errorf("call %s has %d results", id, n)
		}
	}
	for _, worker := range started {
		if !ended[worker.WorkerID] || worker.AgentType != "path-explorer" {
			t.Errorf("the command's result states %+v, which did not end here", worker)
		}
	}
	if len(started) != 2 {
		t.Errorf("the command's result states %d started workers", len(started))
	}
	if len(ended) != 2 || len(carded) != 2 {
		t.Errorf("%d workers ended and %d have a card", len(ended), len(carded))
	}
}

// The card of a worker that a row started is the person's: after a restart it
// still names the worker and its result. The coordinator reads its own row and
// the report, whether the host sends the history or the agent queries it.
func TestAWorkersCardStaysWithThePersonAfterARestart(t *testing.T) {
	state := t.TempDir()
	wiring.CleanupBundledRuntime(t, filepath.Join(state, "config"))
	const name, report = "card-after-restart", "Main is one line"
	var sessionID string
	if !t.Run("the worker delivers", func(t *testing.T) {
		f := openWorkerFlow(t, state, name, "")
		sessionID = f.sess.ID
		f.seed("main.go", "package main\n")
		f.scripts.Push("path-explorer", reads("main.go"), delivers("complete", report))
		f.writesRecords(`INSERT INTO workers(name, agent_type, brief, scope) VALUES ('reader', 'path-explorer', '{\"goal\":\"Read main\",\"done_when\":[\"Main is read\"]}', '{\"mode\":\"read\"}')`)
		f.drain()
	}) {
		return
	}
	var h *wiring.Harness
	scripts := wiring.NewQueuedWorkerScripts()
	model := llmtest.NewRecordingClient(scripts.Mock(&h))
	h = wiring.BuildForTestAt(t, state, wiring.WithLLMClient(model), wiring.WithoutCoordinatorLoop())
	f := reopenedWorkerFlow(t, h, name, sessionID)
	f.scripts = scripts
	worker := f.worker("reader")
	page, err := f.h.Sessions.Manager.Runner.Transcript.GetTranscriptPage(f.ctx, sessionID, api.TranscriptPageQuery{Limit: 100})
	testutil.FailErr(t, "load the chat", err)
	cards := 0
	for _, msg := range page.Messages {
		result := msg.ToolResult
		if result == nil || result.Dispatch == nil {
			continue
		}
		cards++
		if result.Dispatch.WorkerID != worker.Rounds[0].JobID || result.Dispatch.ChildSessionID != worker.Worker.ChildSessionID ||
			msg.WorkerSummary == nil || msg.WorkerSummary.Status != api.WorkerSummaryStatusComplete {
			t.Errorf("the card shows %+v with result %+v", result.Dispatch, msg.WorkerSummary)
		}
	}
	if cards != 1 {
		t.Errorf("the chat shows %d cards", cards)
	}

	parts := f.writesRecords("SELECT 'call', tool FROM message_parts WHERE tool IS NOT NULL")
	if !strings.Contains(parts, "call|"+toolcontract.ToolCommand) || strings.Contains(parts, "call|task") {
		t.Errorf("the agent's own calls are %s", parts)
	}
	if found := f.writesRecords("SELECT 'found', tool, snippet FROM search WHERE query = 'enqueued'"); strings.Contains(found, "found|task") {
		t.Errorf("the agent finds %s", found)
	}
	turns := 0
	for _, request := range model.AllRequests() {
		if len(request.Tools) == 0 {
			continue
		}
		turns++
		started, reports := 0, 0
		for _, msg := range request.Messages {
			for _, call := range msg.ToolCalls {
				if call.Name != toolcontract.ToolCommand {
					t.Errorf("the model reads a call to %s", call.Name)
				}
				if command, _ := call.Args["command"].(string); strings.Contains(command, "INSERT INTO workers") {
					started++
				}
			}
			if msg.Role == api.MessageRoleUser && strings.Contains(msg.Content, report) {
				reports++
			}
		}
		if started != 1 || reports != 1 {
			t.Errorf("the model reads %d starts and %d reports of one worker", started, reports)
		}
	}
	if turns == 0 {
		t.Error("the coordinator sent no request")
	}
}
