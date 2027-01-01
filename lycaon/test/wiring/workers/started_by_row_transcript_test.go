package workers

import (
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// A command can start several workers. When they end, its call still has the one
// result that it returned, each worker has its own card, and the model's history
// names no tool that no chat offers.
func TestWorkersStartedByOneCommandLeaveItsCallWithOneResult(t *testing.T) {
	f := newWorkerFlow(t, "started-by-row")
	f.seed("main.go", "package main\n")
	row := func(name, after string) string {
		return `INSERT INTO workers(name, agent_type, after_workers, brief, scope) VALUES ('` + name + `', 'path-explorer', ` + after + `, '{\"goal\":\"Read main\",\"done_when\":[\"Main is read\"]}', '{\"mode\":\"read\"}'); `
	}
	for range 3 {
		f.scripts.Push("path-explorer", reads("main.go"), delivers("complete", "Read main"))
	}
	call := commandCall(uuid.NewString(), `sqlite3 "$db/records.db" "BEGIN; `+row("first", "NULL")+row("second", "NULL")+row("third", `'[\"first\"]'`)+`COMMIT"`)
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
		if !ended[worker.WorkerID] || worker.AgentType != "path-explorer" || worker.Waiting != (worker.Label == "third") {
			t.Errorf("the command's result states %+v", worker)
		}
	}
	if len(started) != 3 {
		t.Errorf("the command's result states %d started workers", len(started))
	}
	if len(ended) != 3 || len(carded) != 3 {
		t.Errorf("%d workers ended and %d have a card", len(ended), len(carded))
	}
}
