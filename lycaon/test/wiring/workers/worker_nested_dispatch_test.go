package workers

import (
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// Only the coordinator starts, instructs and stops workers, and a worker that
// tries is told so.
func TestAWorkerDirectsNoWorkers(t *testing.T) {
	for _, agentType := range []string{"implementer", "repo-researcher"} {
		t.Run(agentType, func(t *testing.T) {
			f := newWorkerFlow(t, "nested-"+agentType)
			f.seed("parser.go", "package parser\n")
			var writePaths []string
			if agentType == "implementer" {
				writePaths = []string{"parser.go"}
			}
			statement := func(id, sql string) api.ToolCall {
				return api.ToolCall{ID: id, Name: "command", Args: map[string]any{"command": recordrelations.SQLiteCommand(`"$db/records.db"`, sql)}}
			}
			f.scripts.Push(agentType,
				wiring.RecordInsert("start", recordrelations.Workers, wiring.TaskToolArgs(agentType, "Fix the helper.", writePaths...)),
				wiring.RecordInsert("instruct", recordrelations.Instructions, map[string]any{"worker_id": "parent", "text": "Fix the helper."}),
				statement("stop", "UPDATE workers SET stop = 'requested' WHERE name = 'parent';"),
				delivers("complete", "Done."))
			f.start("parent", agentType, "Fix the parser.", writePaths...)
			f.drain()

			child := f.worker("parent").Worker.ChildSessionID
			for _, id := range []string{"start", "instruct", "stop"} {
				refusal := f.readOutcome(child, id).Refusal
				if refusal == nil || refusal.Code != policycode.CommandRecordsReadOnly.String() || refusal.Details["records_directs_workers"] != true {
					t.Errorf("%s = %+v, want the refusal that names the coordinator", id, refusal)
				}
			}
			jobs, err := f.h.Workers.Tasks.ListBySession(f.ctx, f.sess.ProjectID, child)
			testutil.FailErr(t, "list the worker's own jobs", err)
			if len(jobs) != 0 || f.workerCount() != 1 {
				t.Errorf("the worker started %+v", jobs)
			}
		})
	}
}
