package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/orchestration/orchestrationtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerplan/plantest"
	"github.com/lycaon/lycaon/pkg/api"
)

const workersService = "workers"

// rowsFixture starts workers through the task tool or through rows, on the
// same dependencies.
type rowsFixture struct {
	*workerToolsFixture
	rows *WorkerRows
}

func newRowsFixture(t *testing.T) *rowsFixture {
	t.Helper()
	f := newWorkerToolsFixture(t)
	deps := TaskToolDeps{
		Queue: f.queue, Agents: orchestrationtest.Registry(t), Workers: DefaultWorkersConfig(), WorkerRecords: f.records, Reviews: f.ops,
		Plan: plantest.New(t, plantest.Deps(f.records)), ComposePrompt: testComposePrompt, TaskReceipt: f.queue.reads.TaskReceipt,
	}
	testutil.FailErr(t, "register task", RegisterTaskTool(f.reg, deps))
	return &rowsFixture{workerToolsFixture: f, rows: NewWorkerRows(deps, f.queue)}
}

func (f *rowsFixture) store() *recordcommits.Store {
	return recordcommits.New(f.db, db.New(f.db), recordcommits.Options{Services: map[string]recordcommits.Service{workersService: f.rows}, Roots: committedRoots{}})
}

func (f *rowsFixture) preparer(call string) WorkerRowPreparer {
	return WorkerRowPreparer{Rows: f.rows, Tool: tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "coord", ProjectID: testdbseed.DefaultProjectID, ToolCallID: call},
		Source:   tools.InvocationSource{ActiveRootID: "root-id", Roots: []projectroot.RootRef{{ID: "root-id", Path: f.root, IsPrimary: true}}},
	}}
}

func (f *rowsFixture) propose(t *testing.T, call string, rows ...map[string]any) (*recordcommits.Call, *recordcommits.Proposal, error) {
	t.Helper()
	requests := make([]recordrelations.WriteRequest, len(rows))
	for i, values := range rows {
		requests[i] = recordrelations.WriteRequest{
			Relation: recordrelations.Workers, Service: workersService, Op: recordrelations.RequestInsert, Values: values, Settles: recordrelations.SettleCommit,
		}
	}
	c := f.store().Begin("coord", call, "coordinator")
	p, err := c.Propose(t.Context(), "op-"+call, requests, map[string]recordcommits.Preparer{workersService: f.preparer(call)})
	return c, p, err
}

// committedRoots answers that every root holds its commit.
type committedRoots struct{}

func (committedRoots) HoldRoot(context.Context, string, string) (recordcommits.HeldRoot, error) {
	return committedRoots{}, nil
}

func (committedRoots) Verdict(context.Context, string, int64) (recordcommits.RootVerdict, error) {
	return recordcommits.RootCommitted, nil
}

func (committedRoots) Release() {}

// rowOf writes the tool's arguments as a row, nested ones as JSON.
func rowOf(t *testing.T, args map[string]any) map[string]any {
	t.Helper()
	row := map[string]any{}
	for name, value := range args {
		if text, ok := value.(string); ok {
			row[name] = text
			continue
		}
		raw, err := json.Marshal(value)
		testutil.FailErr(t, "encode "+name, err)
		row[name] = string(raw)
	}
	return row
}

var (
	generatedID   = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	generatedTime = regexp.MustCompile(`\d{4}-\d\d-\d\dT[0-9:.]+Z`)
	generatedHash = regexp.MustCompile(`[0-9a-f]{64}`)
)

// started lists everything the starts wrote, with generated values replaced by
// the order in which they first appear.
func (f *rowsFixture) started(t *testing.T) []string {
	t.Helper()
	ids := map[string]string{}
	var out []string
	for _, query := range []string{
		`SELECT * FROM worker_jobs ORDER BY rowid`,
		`SELECT r.* FROM worker_rounds r JOIN worker_jobs j ON j.id = r.job_id ORDER BY j.rowid`,
		`SELECT w.* FROM workers w JOIN worker_rounds r ON r.worker_id = w.id JOIN worker_jobs j ON j.id = r.job_id ORDER BY j.rowid`,
		`SELECT p.* FROM worker_prerequisites p JOIN worker_jobs j ON j.id = p.worker_job_id JOIN worker_jobs q ON q.id = p.prerequisite_id ORDER BY j.rowid, q.rowid`,
	} {
		rows, err := f.db.QueryContext(t.Context(), query)
		testutil.FailErr(t, query, err)
		columns, err := rows.Columns()
		testutil.FailErr(t, "columns", err)
		for rows.Next() {
			cells, targets := make([]any, len(columns)), make([]any, len(columns))
			for i := range cells {
				targets[i] = &cells[i]
			}
			testutil.FailErr(t, "scan", rows.Scan(targets...))
			var line strings.Builder
			for i, cell := range cells {
				fmt.Fprintf(&line, "%s=%v|", columns[i], cell)
			}
			text := strings.ReplaceAll(line.String(), f.root, "ROOT")
			text = generatedTime.ReplaceAllString(generatedHash.ReplaceAllString(text, "HASH"), "TIME")
			out = append(out, generatedID.ReplaceAllStringFunc(text, func(id string) string {
				if ids[id] == "" {
					ids[id] = fmt.Sprintf("id%d", len(ids))
				}
				return ids[id]
			}))
		}
		testutil.FailErr(t, "rows", errors.Join(rows.Err(), rows.Close()))
	}
	return out
}

// generatedStart is a call a coordinator could write, valid or not.
func generatedStart(rng *rand.Rand, n int) map[string]any {
	texts := []string{"plain", "with `backticks` and 'quotes'", "two\nlines\n\n- and a list", `"double" \ and \n`, "ünïcode ✓", " padded "}
	pick := func(from []string) string { return from[rng.IntN(len(from))] }
	some := func(most int) []any {
		list := make([]any, rng.IntN(most+1))
		for i := range list {
			list[i] = fmt.Sprintf("%s %d", pick(texts), i)
		}
		return list
	}
	args := map[string]any{
		"agent_type": pick([]string{"repo-researcher", "implementer", "implementer", "nobody"}),
		"brief":      map[string]any{"goal": pick(texts), "done_when": append(some(5), pick(texts)), "known_facts": some(7)},
	}
	if rng.IntN(5) > 0 {
		args["name"] = fmt.Sprintf("worker-%d", rng.IntN(n+1))
	}
	if rng.IntN(3) > 0 {
		scope := map[string]any{"mode": pick([]string{"read", "write"})}
		if rng.IntN(2) > 0 {
			scope["paths"] = []any{"src/**", fmt.Sprintf("dir %d/*.go", n)}
		}
		args["scope"] = scope
	}
	if rng.IntN(3) == 0 {
		args["files"] = []any{"a.go", "with space.go"}
	}
	if rng.IntN(3) == 0 {
		args["shared_context"] = pick(texts)
	}
	if rng.IntN(3) == 0 {
		args["after_workers"] = []any{fmt.Sprintf("worker-%d", rng.IntN(n+1))}
	}
	return args
}

// A row starts exactly the worker that the task tool starts from the same
// arguments, and refuses with the same code and facts, whether the commit is
// applied at once, after a root, or by the host that recovers it.
func TestInsertedWorkerIsTheTaskToolsWorker(t *testing.T) {
	routes := map[string]func(*testing.T, *rowsFixture, *recordcommits.Call, *recordcommits.Proposal) error{
		"direct": func(t *testing.T, _ *rowsFixture, c *recordcommits.Call, p *recordcommits.Proposal) error {
			_, err := c.Commit(t.Context(), p)
			return err
		},
		"after a root": func(t *testing.T, _ *rowsFixture, c *recordcommits.Call, p *recordcommits.Proposal) error {
			pending, err := c.Prepare(t.Context(), p, "root", 1)
			if err != nil {
				return err
			}
			record, err := pending.Finish(t.Context(), recordcommits.RootCommitted)
			return errors.Join(err, record.Err())
		},
		"recovery": func(t *testing.T, f *rowsFixture, c *recordcommits.Call, p *recordcommits.Proposal) error {
			pending, err := c.Prepare(t.Context(), p, "root", 1)
			if err != nil {
				return err
			}
			pending.Release()
			testutil.FailErr(t, "recover", f.store().Recover(t.Context(), "coord"))
			var outcome string
			testutil.FailErr(t, "read outcome", f.db.QueryRowContext(t.Context(), `SELECT commit_outcome FROM record_commits WHERE tool_call_id = ?`, p.Requests()[0].Values["call"]).Scan(&outcome))
			var decided recordcommits.Outcome
			testutil.FailErr(t, "decode outcome", json.Unmarshal([]byte(outcome), &decided))
			return decided.Err()
		},
	}
	for name, route := range routes {
		t.Run(name, func(t *testing.T) {
			rng := rand.New(rand.NewPCG(1, 2))
			byTool, byRow := newRowsFixture(t), newRowsFixture(t)
			accepted, refused := 0, 0
			for n := range 60 {
				args, call := generatedStart(rng, n), fmt.Sprintf("call-%d", n)
				_, toolErr := byTool.run(t, "task", call, args)
				row := rowOf(t, args)
				row["call"] = call
				c, p, rowErr := byRow.propose(t, call, row)
				if rowErr == nil {
					rowErr = route(t, byRow, c, p)
				}
				if toolErr == nil && rowErr == nil {
					accepted++
				} else {
					refused++
					sameRefusal(t, args, toolErr, rowErr)
				}
				if tool, rows := byTool.started(t), byRow.started(t); !slices.Equal(tool, rows) {
					t.Fatalf("after %v\ntool %s\nrows %s", args, strings.Join(tool, "\n"), strings.Join(rows, "\n"))
				}
			}
			if accepted < 5 || refused < 5 {
				t.Fatalf("generated %d accepted and %d refused starts", accepted, refused)
			}
		})
	}
}

func sameRefusal(t *testing.T, args map[string]any, toolErr, rowErr error) {
	t.Helper()
	tool := toolrejection.AsToolReject(toolErr)
	var row *recordrelations.RequestRefusedError
	if tool == nil || !errors.As(rowErr, &row) {
		t.Fatalf("%v: tool %v, row %v", args, toolErr, rowErr)
	}
	toolFacts, err := json.Marshal(tool.Data)
	testutil.FailErr(t, "tool facts", err)
	rowFacts, err := json.Marshal(row.Data)
	testutil.FailErr(t, "row facts", err)
	if tool.Code != row.Code || string(toolFacts) != string(rowFacts) || row.Position != 1 {
		t.Fatalf("%v: tool %s %s, row %s %s", args, tool.Code, toolFacts, row.Code, rowFacts)
	}
}

// Several rows of one command start several workers, each on the command's own
// call. One refused row starts none of them.
func TestOneCommitStartsAllItsWorkersOrNone(t *testing.T) {
	f := newRowsFixture(t)
	row := func(name string) map[string]any {
		return map[string]any{"name": name, "agent_type": "repo-researcher", "brief": `{"goal":"look","done_when":["seen"]}`, "results_ahead": int64(3)}
	}
	c, p, err := f.propose(t, "two", row("one"), row("two"))
	testutil.FailErr(t, "propose", err)
	record, err := c.Commit(t.Context(), p)
	testutil.FailErr(t, "commit", err)
	if got := record.CommitOutcome.Rows; len(got) != 2 || got[0].JobID == got[1].JobID || got[0].Outcome != workerStarted || got[0].Round != 1 {
		t.Fatalf("started %+v", got)
	}
	for _, started := range record.CommitOutcome.Rows {
		job, ok := f.queue.reads.Get(started.JobID)
		if !ok || job.SourceToolCallID != "two" {
			t.Fatalf("job %+v", job)
		}
		w, err := f.records.Worker(t.Context(), f.coord, started.RowID)
		testutil.FailErr(t, "worker", err)
		if w.ResultsAhead != 3 {
			t.Fatalf("worker %+v", w)
		}
	}
	before := countJobs(t, f.db)
	c, p, err = f.propose(t, "taken", row("three"), row("one"))
	if err == nil {
		_, err = c.Commit(t.Context(), p)
	}
	var refused *recordrelations.RequestRefusedError
	if !errors.As(err, &refused) || refused.Position != 2 || countJobs(t, f.db) != before {
		t.Fatalf("a taken name: %v, %d jobs", err, countJobs(t, f.db))
	}
}

// A changed results_ahead changes that value and nothing else of the worker.
func TestUpdatedResultsAheadStartsAndStopsNothing(t *testing.T) {
	f := newRowsFixture(t)
	before, err := f.records.Worker(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "worker", err)
	jobs := countJobs(t, f.db)
	c := f.store().Begin("coord", "call", "coordinator")
	p, err := c.Propose(t.Context(), "op", []recordrelations.WriteRequest{{
		Relation: recordrelations.Workers, Service: workersService, Op: recordrelations.RequestUpdate, Settles: recordrelations.SettleCommit,
		Before: map[string]any{"worker_id": f.workerID, "results_ahead": before.ResultsAhead}, Values: map[string]any{"results_ahead": before.ResultsAhead + 4},
	}}, map[string]recordcommits.Preparer{workersService: f.preparer("call")})
	testutil.FailErr(t, "propose", err)
	_, err = c.Commit(t.Context(), p)
	testutil.FailErr(t, "commit", err)
	after, err := f.records.Worker(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "worker again", err)
	if after.ResultsAhead != before.ResultsAhead+4 || countJobs(t, f.db) != jobs {
		t.Fatalf("worker %+v, %d jobs", after, countJobs(t, f.db))
	}
	after.ResultsAhead, after.UpdatedAt = before.ResultsAhead, before.UpdatedAt
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("changed\n%+v\nto\n%+v", before, after)
	}
}

// While a session stops, a row is refused as stopped and starts nothing.
func TestInsertedWorkerIsRefusedDuringAStop(t *testing.T) {
	f := newRowsFixture(t)
	c, p, err := f.propose(t, "call", map[string]any{"agent_type": "repo-researcher", "brief": `{"goal":"look","done_when":["seen"]}`})
	testutil.FailErr(t, "propose", err)
	f.queue.SetSessionAdmission(func(context.Context, string) (func(), error) { return nil, lifecycle.ErrStopping })
	_, err = c.Commit(t.Context(), p)
	var refused *recordrelations.RequestInvalidError
	if !errors.As(err, &refused) || refused.Reason != recordcommits.ReasonStopped || countJobs(t, f.db) != 0 {
		t.Fatalf("start during a stop: %v, %d jobs", err, countJobs(t, f.db))
	}
}

// The scopes a commit already starts count as occupied for its later rows.
func TestLaterRowsSeeTheScopesBeforeThem(t *testing.T) {
	f := newRowsFixture(t)
	preparer := f.preparer("call")
	var seen []int
	preparer.Admit = func(_ context.Context, _ map[string]any, earlier []api.TaskScope) error {
		seen = append(seen, len(earlier))
		return nil
	}
	row := recordrelations.WriteRequest{Relation: recordrelations.Workers, Op: recordrelations.RequestInsert,
		Values: map[string]any{"agent_type": "implementer", "brief": `{"goal":"change","done_when":["done"]}`}}
	_, err := preparer.Prepare(t.Context(), recordcommits.Commit{Key: recordcommits.Key{SessionID: "coord", OperationID: "op", Position: 1}, ToolCallID: "call"},
		[]recordrelations.WriteRequest{row, row, row})
	testutil.FailErr(t, "prepare", err)
	if !slices.Equal(seen, []int{0, 1, 2}) {
		t.Fatalf("earlier scopes %v", seen)
	}
}
