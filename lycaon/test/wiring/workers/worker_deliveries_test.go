package workers

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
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

// workFor is what a round of the agent does before it may report the status: a
// complete result needs work that shows in the round.
func workFor(agent, status string) []api.ToolCall {
	switch {
	case status != "complete":
		return nil
	case agent == "implementer":
		return []api.ToolCall{writes("main.go", "package main\n\nfunc main() {}\n")}
	default:
		return []api.ToolCall{reads("main.go")}
	}
}

// sameForBothRounds leaves out what an observation takes from its own round: its
// handle, and the excerpt with the ID of its program.
func sameForBothRounds(g *api.CitationGrounding) api.CitationGrounding {
	if g == nil {
		return api.CitationGrounding{}
	}
	out := *g
	out.EvidenceRecords = slices.Clone(g.EvidenceRecords)
	for i := range out.EvidenceRecords {
		out.EvidenceRecords[i].Handle, out.EvidenceRecords[i].Excerpt = "", ""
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
				work := workFor(agent, status)
				f.scripts.Push(agent, append(workFor(agent, status), delivers(status, "Read main"), delivers(status, "Too late"))...)
				f.start(tool, agent, "Read main")
				f.drain()
				f.scripts.Push(agent, append(workFor(agent, status), runsOnRecords(deliveryInsert(status, "Read main")), delivers(status, "Too late"))...)
				f.start(row, agent, "Read main")
				f.drain()

				byTool, byRow := f.settledReport(tool), f.settledReport(row)
				if byTool.Status != byRow.Status || !reflect.DeepEqual(byTool.CompletionReport, byRow.CompletionReport) || !reflect.DeepEqual(sameForBothRounds(byTool.Grounding), sameForBothRounds(byRow.Grounding)) {
					t.Errorf("tool delivered %s %+v %+v\nrow delivered  %s %+v %+v", byTool.Status, byTool.CompletionReport, byTool.Grounding, byRow.Status, byRow.CompletionReport, byRow.Grounding)
				}
				if byRow.CompletionReport == nil || byRow.CompletionReport.Brief != "Read main" {
					t.Errorf("row delivered %+v", byRow.CompletionReport)
				}
				for _, name := range []string{tool, row} {
					if revision, root := f.deliveredSource(name); revision == "" || root == "" {
						t.Errorf("%s delivered unnamed source %q in %q", name, revision, root)
					}
				}
				if got := f.toolResults(row); len(got) != len(work)+1 {
					t.Errorf("the round made %d calls, want %d that end with the delivery", len(got), len(work)+1)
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
	second := deliveryInsert("partial", "Second")
	for name, c := range map[string]struct {
		program   string
		code      policycode.Code
		delivered string
	}{
		"two rows at once": {`sqlite3 "$db/records.db" "` + first + second + `"`, policycode.RecordTurnEndNotAlone, "Later"},
		"second command":   {`sqlite3 "$db/records.db" "` + first + `"; sqlite3 "$db/records.db" "` + second + `"`, policycode.RecordAfterTurnEnd, "First"},
		"command after it": {`sqlite3 "$db/records.db" "` + first + `"; cat missing.txt`, policycode.RecordAfterTurnEnd, "First"},
	} {
		t.Run(name, func(t *testing.T) {
			f.t = t
			worker := strings.ReplaceAll(name, " ", "-")
			f.scripts.Push("path-explorer", reads("main.go"), commandCall(uuid.NewString(), c.program), delivers("partial", "Later"))
			f.start(worker, "path-explorer", "Read main")
			f.drain()
			if got := f.settledReport(worker); got.CompletionReport == nil || got.CompletionReport.Brief != c.delivered {
				t.Errorf("the round delivered %+v", got.CompletionReport)
			}
			if results := f.toolResults(worker); len(results) < 2 || !strings.Contains(results[1].Content, c.code.String()) {
				t.Errorf("the round made %d calls, the last with %s", len(results), results[len(results)-1].Content)
			}
		})
	}
}

// A command that waits longer than its call delivers when it ends. The worker
// gets no further turn, and the report belongs to the call that made it.
func TestAParkedCommandDeliversWhenItEnds(t *testing.T) {
	clock := programtest.NewManualClock()
	f := newWorkerFlow(t, "parked-delivery", wiring.WithProgramClock(clock))
	f.seed("main.go", "package main\n")
	wait := toolcontract.ProgramParkThreshold + time.Second
	program := fmt.Sprintf(`sleep %d; sqlite3 "$db/records.db" "%s"`, int(wait.Seconds()), deliveryInsert("complete", "Edited main"))
	f.scripts.Push("implementer", append(workFor("implementer", "complete"), commandCall(uuid.NewString(), program), delivers("partial", "Too late"))...)
	f.start("parked", "implementer", "Edit main")
	f.drain()
	status := func() api.WorkerStatus {
		task, found, err := f.h.Workers.Tasks.ReadTask(f.ctx, f.worker("parked").Rounds[0].JobID)
		testutil.FailErr(t, "read the job", err)
		if !found {
			t.Fatal("the worker has no job")
		}
		return task.Status
	}
	if got := status(); got != api.WorkerStatusWaiting {
		t.Fatalf("the job is %s while its command sleeps", got)
	}
	testutil.WaitFor(t, "sleep timer", func() bool { return slices.Contains(clock.TimersDue(), wait) })
	clock.Advance(wait)
	testutil.WaitFor(t, "job resumed", func() bool { return status() != api.WorkerStatusWaiting })
	f.drain()

	if got := f.settledReport("parked"); got.CompletionReport == nil || got.CompletionReport.Brief != "Edited main" {
		t.Errorf("the round delivered %+v", got.CompletionReport)
	}
	if revision, root := f.deliveredSource("parked"); revision == "" || root == "" {
		t.Errorf("delivered unnamed source %q in %q", revision, root)
	}
	results := f.toolResults("parked")
	if len(results) != 2 || results[1].WorkerReport == nil {
		t.Errorf("the round made %d calls, the last with report %+v", len(results), results[len(results)-1].WorkerReport)
	}
}

// A refused row delivers nothing, and the round goes on until one is accepted.
func TestARefusedDeliveryLeavesTheRoundOpen(t *testing.T) {
	f := newWorkerFlow(t, "refused-delivery")
	f.seed("main.go", "package main\n")
	f.scripts.Push("path-explorer", reads("main.go"),
		runsOnRecords(`INSERT INTO deliveries(summary) VALUES ('No status');`),
		runsOnRecords(`INSERT INTO deliveries(leg_status, summary, findings) VALUES ('complete', 'Not JSON', 'text');`),
		runsOnRecords(deliveryInsert("complete", "Accepted")))
	f.start("retry", "path-explorer", "Read main")
	f.drain()
	if got := f.settledReport("retry"); got.CompletionReport == nil || got.CompletionReport.Brief != "Accepted" {
		t.Errorf("the round delivered %+v", got.CompletionReport)
	}
	results := f.toolResults("retry")
	if len(results) != 4 {
		t.Fatalf("the round made %d calls", len(results))
	}
	results = results[1:]
	for i, column := range []string{"leg_status", "findings"} {
		if got := results[i].Content; !strings.Contains(got, policycode.ToolArgsInvalid.String()) || !strings.Contains(got, column) {
			t.Errorf("refusal %d does not name %s: %s", i+1, column, got)
		}
	}
}
