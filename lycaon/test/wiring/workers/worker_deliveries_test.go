package workers

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func deliveryInsert(status, summary string) string {
	return fmt.Sprintf(`INSERT INTO deliveries(leg_status, summary, objectives_met) VALUES ('%s', '%s', '[\"%s\"]');`, status, summary, summary)
}

func runsOnRecords(sql string) api.ToolCall {
	return commandCall(uuid.NewString(), `sqlite3 "$db/records.db" "`+sql+`"`)
}

// settledReport is what the worker's only round left for its coordinator.
func (f *workerFlow) settledReport(name string) api.WorkerResult {
	f.t.Helper()
	var raw string
	testutil.FailErr(f.t, "read result of "+name, f.h.DB.QueryRowContext(f.ctx,
		`SELECT result_json FROM worker_results WHERE worker_job_id = ?`, f.worker(name).Rounds[0].JobID).Scan(&raw))
	var out api.WorkerResult
	testutil.FailErr(f.t, "decode result of "+name, json.Unmarshal([]byte(raw), &out))
	return out
}

// deliveredSource is the workspace content that the worker's round delivered.
func (f *workerFlow) deliveredSource(name string) (revision, rootDigest string) {
	f.t.Helper()
	testutil.FailErr(f.t, "read delivery of "+name, f.h.DB.QueryRowContext(f.ctx,
		`SELECT source_revision, source_root_digest FROM worker_deliveries WHERE job_id = ?`, f.worker(name).Rounds[0].JobID).Scan(&revision, &rootDigest))
	return revision, rootDigest
}

func (f *workerFlow) toolResults(name string) []*api.ToolResult {
	f.t.Helper()
	task, found, err := f.h.Workers.Tasks.ReadTask(f.ctx, f.worker(name).Rounds[0].JobID)
	testutil.FailErr(f.t, "load job of "+name, err)
	if !found {
		f.t.Fatalf("%s has no job", name)
	}
	messages, err := f.h.Store.Transcript.GetMessages(f.ctx, task.ChildSessionID)
	testutil.FailErr(f.t, "load transcript of "+name, err)
	var out []*api.ToolResult
	for _, msg := range messages {
		if msg.ToolResult != nil {
			out = append(out, msg.ToolResult)
		}
	}
	return out
}

// A row delivers the result that the complete_leg tool delivers from the same
// values, and ends the round with its command.
func TestADeliveredRowIsTheToolsResult(t *testing.T) {
	f := newWorkerFlow(t, "delivered-rows")
	f.seed("main.go", "package main\n")
	for _, agent := range []string{"path-explorer", "implementer"} {
		for _, status := range []string{"complete", "partial", "blocked"} {
			t.Run(agent+"/"+status, func(t *testing.T) {
				f.t = t
				tool, row := agent+"-"+status+"-tool", agent+"-"+status+"-row"
				f.scripts.Push(agent, delivers(status, "Read main"), delivers(status, "Too late"))
				f.start(tool, agent, "Read main")
				f.drain()
				f.scripts.Push(agent, runsOnRecords(deliveryInsert(status, "Read main")), delivers(status, "Too late"))
				f.start(row, agent, "Read main")
				f.drain()

				byTool, byRow := f.settledReport(tool), f.settledReport(row)
				if byTool.Status != byRow.Status || !reflect.DeepEqual(byTool.CompletionReport, byRow.CompletionReport) || !reflect.DeepEqual(byTool.Grounding, byRow.Grounding) {
					t.Errorf("tool delivered %s %+v\nrow delivered  %s %+v", byTool.Status, byTool.CompletionReport, byRow.Status, byRow.CompletionReport)
				}
				if byRow.CompletionReport == nil || byRow.CompletionReport.Brief != "Read main" {
					t.Errorf("row delivered %+v", byRow.CompletionReport)
				}
				for _, name := range []string{tool, row} {
					if revision, root := f.deliveredSource(name); revision == "" || root == "" {
						t.Errorf("%s delivered unnamed source %q in %q", name, revision, root)
					}
				}
				if got := f.toolResults(row); len(got) != 1 {
					t.Errorf("the round made %d calls, want the delivery alone", len(got))
				}
			})
		}
	}
}

// What follows a delivery in its command decides nothing about it: a refused
// second row or a failing program leaves the first in place and ends the round.
func TestARoundEndsWithItsFirstDelivery(t *testing.T) {
	f := newWorkerFlow(t, "first-delivery")
	f.seed("main.go", "package main\n")
	first := deliveryInsert("complete", "First")
	for name, c := range map[string]struct{ program, code string }{
		"second row":     {`sqlite3 "$db/records.db" "` + first + deliveryInsert("partial", "Second") + `"`, policycode.CompleteLegRoundDelivered.String()},
		"second command": {`sqlite3 "$db/records.db" "` + first + `"; sqlite3 "$db/records.db" "` + deliveryInsert("partial", "Second") + `"`, policycode.CompleteLegRoundDelivered.String()},
		"failure":        {`sqlite3 "$db/records.db" "` + first + `"; cat missing.txt`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f.t = t
			worker := strings.ReplaceAll(name, " ", "-")
			f.scripts.Push("path-explorer", commandCall(uuid.NewString(), c.program), delivers("partial", "Too late"))
			f.start(worker, "path-explorer", "Read main")
			f.drain()
			if got := f.settledReport(worker); got.CompletionReport == nil || got.CompletionReport.Brief != "First" {
				t.Errorf("the round delivered %+v", got.CompletionReport)
			}
			results := f.toolResults(worker)
			if len(results) != 1 || !strings.Contains(results[0].Content, c.code) {
				t.Errorf("the round made %d calls: %+v", len(results), results)
			}
		})
	}
}

// A refused row delivers nothing, and the round goes on until one is accepted.
func TestARefusedDeliveryLeavesTheRoundOpen(t *testing.T) {
	f := newWorkerFlow(t, "refused-delivery")
	f.seed("main.go", "package main\n")
	f.scripts.Push("path-explorer",
		runsOnRecords(`INSERT INTO deliveries(summary) VALUES ('No status');`),
		runsOnRecords(`INSERT INTO deliveries(leg_status, summary, findings) VALUES ('complete', 'Not JSON', 'text');`),
		runsOnRecords(deliveryInsert("complete", "Accepted")))
	f.start("retry", "path-explorer", "Read main")
	f.drain()
	if got := f.settledReport("retry"); got.CompletionReport == nil || got.CompletionReport.Brief != "Accepted" {
		t.Errorf("the round delivered %+v", got.CompletionReport)
	}
	results := f.toolResults("retry")
	if len(results) != 3 {
		t.Fatalf("the round made %d calls", len(results))
	}
	for i, code := range []string{policycode.CompleteLegStatusRequired.String(), policycode.ToolArgsInvalid.String()} {
		if !strings.Contains(results[i].Content, code) {
			t.Errorf("refusal %d does not carry %s: %s", i+1, code, results[i].Content)
		}
	}
}
