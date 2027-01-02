package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/orchestration/orchestrationtest"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/workeradmission/admissiontest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerplan/plantest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

var workersService, _ = recordrelations.WriteService(recordrelations.Workers)

// rowsFixture starts workers through rows, step by step.
type rowsFixture struct {
	*workerToolsFixture
	rows *WorkerRows
	// What the host decides from, which a test may change at any time.
	webOff, planWithdrawn, noFolders, copied bool
	head                                     string
	headErr                                  error
	guard                                    func(earlier []api.WorkerTask) error
	asked                                    func()
}

// IsApproved answers for every plan of the fixture.
func (f *rowsFixture) IsApproved(context.Context, string, string) (bool, error) {
	return !f.planWithdrawn, nil
}

// HeadSHA is the commit that the fixture's folder has checked out.
func (f *rowsFixture) HeadSHA(context.Context, string) (string, error) {
	if f.headErr != nil {
		return "", f.headErr
	}
	return f.head, nil
}

func newRowsFixture(t *testing.T) *rowsFixture {
	t.Helper()
	f := &rowsFixture{workerToolsFixture: newWorkerToolsFixture(t), head: "first", guard: func([]api.WorkerTask) error { return nil }}
	for _, name := range []string{"a.go", "with space.go", "plan.go", "other.go"} {
		testutil.FailErr(t, "seed "+name, os.WriteFile(filepath.Join(f.root, name), []byte("package fixture\n"), 0o644))
	}
	plan := plantest.Deps(f.records)
	plan.Approvals = f
	deps := StartDeps{Coordination: admissiontest.Allow(),
		Queue: f.queue, Tasks: f.queue.reads, Agents: orchestrationtest.Registry(t), Workers: DefaultWorkersConfig(), WorkerRecords: f.records, Reviews: f.ops,
		Plan: plantest.New(t, plan), ComposePrompt: testComposePrompt,
		WebSearchEnabled: func() bool { return !f.webOff }, HeadSHA: f,
	}
	stops := StopDeps{Cancel: &CancelService{Queue: f.queue, Tasks: f.queue.reads}, Workers: f.ops}
	f.rows = NewWorkerRows(deps, stops, f.queue, f.rowHost.Rounds, RowGuard{
		Start: func(_ context.Context, _ string, _ map[string]any, earlier []api.WorkerTask) error {
			return f.guard(earlier)
		},
		Instruct: func(context.Context, string, map[string]any) error { return nil },
		Rules:    allowsEveryRow.judge,
	})
	return f
}

func (f *rowsFixture) store() *recordcommits.Store {
	return recordcommits.New(f.db, db.New(f.db), recordcommits.Options{Services: map[string]recordcommits.Service{workersService: f.rows}, Roots: committedRoots{}})
}

func (f *rowsFixture) toolContext(call string) tools.ToolContext {
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "coord", ProjectID: testdbseed.DefaultProjectID, ToolCallID: call},
	}
	if !f.noFolders {
		tc.Source.ActiveRootID, tc.Source.Roots = "root-id", []projectroot.RootRef{{ID: "root-id", Path: f.root, IsPrimary: true}}
	}
	return tc
}

// admission prepares the rows and asks a person who answers after f.asked.
func (f *rowsFixture) admission(call string) recordcommits.Admission {
	admission := recordcommits.Admission{Admit: func(context.Context, []recordrelations.WriteRequest) (map[string]recordcommits.Preparer, error) {
		return map[string]recordcommits.Preparer{workersService: WorkerRowPreparer{Rows: f.rows, Tool: f.toolContext(call)}}, nil
	}}
	if f.asked != nil {
		admission.Approve = func(ctx context.Context, _ []recordrelations.WriteRequest, answered recordcommits.Answered) error {
			f.asked()
			_, err := answered(ctx, "approval")
			return err
		}
	}
	return admission
}

// workerRequest builds a request as the product does, from the operation's declaration.
func workerRequest(t *testing.T, operation string, r recordrelations.WriteRequest) recordrelations.WriteRequest {
	t.Helper()
	relation, _ := recordrelations.Lookup(string(recordrelations.Workers))
	op, ok := relation.Write.OperationByID(operation)
	if !ok {
		t.Fatalf("workers declares no operation %s", operation)
	}
	return op.Request(recordrelations.Workers, r)
}

func (f *rowsFixture) propose(t *testing.T, call string, rows ...map[string]any) (*recordcommits.Call, *recordcommits.Proposal, error) {
	t.Helper()
	requests := make([]recordrelations.WriteRequest, len(rows))
	for i, values := range rows {
		requests[i] = workerRequest(t, "workers.insert", recordrelations.WriteRequest{Op: recordrelations.RequestInsert, Values: values, Copied: f.copied})
	}
	c := f.store().Begin("coord", call, "coordinator")
	p, err := c.Propose(t.Context(), "op-"+call, requests, f.admission(call))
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

// rowOf writes a start as a row, its nested values as JSON.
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
	generatedKey  = regexp.MustCompile(`workspace_key=[0-9a-f]{16}`)
	rowRequest    = regexp.MustCompile(`op-call(-\d+)?/1/1:`)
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
		for _, line := range f.lines(t, query) {
			text := strings.ReplaceAll(line, f.root, "ROOT")
			text = generatedKey.ReplaceAllString(text, "workspace_key=KEY")
			// A row's operation also names its request.
			text = rowRequest.ReplaceAllString(text, "")
			text = generatedTime.ReplaceAllString(generatedHash.ReplaceAllString(text, "HASH"), "TIME")
			out = append(out, generatedID.ReplaceAllStringFunc(text, func(id string) string {
				if ids[id] == "" {
					ids[id] = fmt.Sprintf("id%d", len(ids))
				}
				return ids[id]
			}))
		}
	}
	return out
}

// lines prints each row of query as its columns and values.
func (f *rowsFixture) lines(t *testing.T, query string) (out []string) {
	t.Helper()
	rows, err := f.db.QueryContext(t.Context(), query)
	testutil.FailErr(t, query, err)
	defer func() { _ = rows.Close() }()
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
		out = append(out, line.String())
	}
	testutil.FailErr(t, "rows", rows.Err())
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

// Whether a commit is applied at once, after a root, or by the host that
// recovers it, its row starts the same worker or is refused for the same reason.
func TestEveryRouteOfACommitStartsTheSameWorker(t *testing.T) {
	routes := map[string]func(*testing.T, *rowsFixture, *recordcommits.Call, *recordcommits.Proposal) error{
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
			direct, routed := newRowsFixture(t), newRowsFixture(t)
			accepted, refused := 0, 0
			for n := range 60 {
				args, call := generatedStart(rng, n), fmt.Sprintf("call-%d", n)
				row := rowOf(t, args)
				row["call"] = call
				c, p, directErr := direct.propose(t, call, row)
				if directErr == nil {
					_, directErr = c.Commit(t.Context(), p)
				}
				c, p, routedErr := routed.propose(t, call, row)
				if routedErr == nil {
					routedErr = route(t, routed, c, p)
				}
				if directErr == nil && routedErr == nil {
					accepted++
					routed.keptCriteria(t, args)
				} else {
					refused++
					sameRefusal(t, args, directErr, routedErr)
				}
				if want, got := direct.started(t), routed.started(t); !slices.Equal(want, got) {
					t.Fatalf("after %v\nat once %s\nrouted %s", args, strings.Join(want, "\n"), strings.Join(got, "\n"))
				}
			}
			if accepted < 5 || refused < 5 {
				t.Fatalf("generated %d accepted and %d refused starts", accepted, refused)
			}
		})
	}
}

// keptCriteria compares the newest worker's stored done_when with the row's.
// Only the white space around an item may go.
func (f *rowsFixture) keptCriteria(t *testing.T, args map[string]any) {
	t.Helper()
	var raw string
	testutil.FailErr(t, "read charter", f.db.QueryRowContext(t.Context(), `SELECT charter_json FROM workers ORDER BY rowid DESC LIMIT 1`).Scan(&raw))
	var charter api.WorkerTaskCharter
	testutil.FailErr(t, "decode charter", json.Unmarshal([]byte(raw), &charter))
	var want []string
	for _, item := range args["brief"].(map[string]any)["done_when"].([]any) {
		want = append(want, strings.TrimSpace(item.(string)))
	}
	if !slices.Equal(charter.DoneWhen, want) {
		t.Fatalf("stored done_when %q, want %q", charter.DoneWhen, want)
	}
}

func sameRefusal(t *testing.T, args map[string]any, wantErr, gotErr error) {
	t.Helper()
	var want, got *recordrelations.RequestRefusedError
	if !errors.As(wantErr, &want) || !errors.As(gotErr, &got) {
		t.Fatalf("%v: %v, want %v", args, gotErr, wantErr)
	}
	wantFacts, err := json.Marshal(want.Data)
	testutil.FailErr(t, "wanted facts", err)
	gotFacts, err := json.Marshal(got.Data)
	testutil.FailErr(t, "facts", err)
	if want.Code != got.Code || string(wantFacts) != string(gotFacts) || got.Position != 1 {
		t.Fatalf("%v: %s %s, want %s %s", args, got.Code, gotFacts, want.Code, wantFacts)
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
		if !ok || job.SourceCall.ID != "two" {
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

// A worker may wait for one that the same commit starts before it, as it may for
// one of an earlier commit.
func TestAWorkerWaitsForOneOfItsOwnCommit(t *testing.T) {
	f := newRowsFixture(t)
	row := func(name string, after ...string) map[string]any {
		out := map[string]any{"name": name, "agent_type": "repo-researcher", "brief": `{"goal":"look","done_when":["seen"]}`}
		if len(after) > 0 {
			raw, err := json.Marshal(after)
			testutil.FailErr(t, "encode the producers", err)
			out["after_workers"] = string(raw)
		}
		return out
	}
	c, p, err := f.propose(t, "both", row("producer"), row("consumer", "producer"))
	testutil.FailErr(t, "propose", err)
	record, err := c.Commit(t.Context(), p)
	testutil.FailErr(t, "commit", err)
	rows := record.CommitOutcome.Rows
	job, ok := f.queue.reads.Get(rows[1].JobID)
	if !ok || !slices.Equal(job.AfterWorkers, []string{rows[0].JobID}) || rows[0].Outcome != workerStarted || rows[1].Outcome != workerQueued {
		t.Fatalf("rows %+v, consumer %+v", rows, job)
	}
	// A name that only a later row gives belongs to nobody yet.
	c, p, err = f.propose(t, "reversed", row("early", "late"), row("late"))
	if err == nil {
		_, err = c.Commit(t.Context(), p)
	}
	var refused *recordrelations.RequestRefusedError
	if !errors.As(err, &refused) || refused.Code != policycode.WorkerNameUnknown || refused.Position != 1 {
		t.Fatalf("a producer of a later row: %v", err)
	}
}

// stopRow stops the named worker by a row, with the fixture's provenance.
func (f *rowsFixture) stopRow(t *testing.T, call, name, reason string) error {
	t.Helper()
	w, err := f.records.Resolve(t.Context(), f.coord, name)
	testutil.FailErr(t, "resolve "+name, err)
	c := f.store().Begin("coord", call, "coordinator")
	p, err := c.Propose(t.Context(), "op-"+call, []recordrelations.WriteRequest{workerRequest(t, "workers.stop", recordrelations.WriteRequest{
		Op: recordrelations.RequestUpdate, Columns: []string{"stop", "stop_reason"},
		Before: map[string]any{"worker_id": w.ID, "name": w.Name}, Values: map[string]any{"stop": "requested", "stop_reason": reason}, Copied: f.copied,
	})}, f.admission(call))
	if err != nil {
		return err
	}
	_, err = c.Commit(t.Context(), p)
	return err
}

// A worker that waits for another is withdrawn: its round never runs, and the
// worker it waited for is untouched.
func TestAStopWithdrawsAWaitingWorker(t *testing.T) {
	f := newRowsFixture(t)
	brief := map[string]any{"goal": "look", "done_when": []any{"seen"}}
	producer, err := f.start(t, "producer", map[string]any{"name": "producer", "agent_type": "repo-researcher", "brief": brief})
	testutil.FailErr(t, "start the producer", err)
	target, err := f.start(t, "target", map[string]any{"name": "target", "agent_type": "repo-researcher", "brief": brief, "after_workers": []any{"producer"}})
	testutil.FailErr(t, "start the waiting worker", err)
	row, err := f.stop(t, "stop", "target", "with `backticks`\nand a line")
	testutil.FailErr(t, "stop", err)
	w, err := f.records.Worker(t.Context(), f.coord, target.RowID)
	testutil.FailErr(t, "worker", err)
	if row.Outcome != workerWithdrawn || w.ClosedAt == "" || w.ClosedReason != "with `backticks`\nand a line" {
		t.Fatalf("row %+v, worker %+v", row, w)
	}
	for id, want := range map[string]api.WorkerStatus{producer.JobID: api.WorkerStatusPending, target.JobID: api.WorkerStatusCanceled} {
		if job, ok := f.queue.reads.Get(id); !ok || job.Status != want {
			t.Fatalf("job %+v, want %s", job, want)
		}
	}
}

// A withdrawn worker is closed with the settlement of its waiting round, also
// when the host ends before it carried out the stop.
func TestAWithdrawnWorkerClosesAfterARestart(t *testing.T) {
	f := newRowsFixture(t)
	for _, args := range []map[string]any{
		{"name": "producer", "agent_type": "repo-researcher", "brief": map[string]any{"goal": "look", "done_when": []any{"seen"}}},
		{"name": "target", "agent_type": "repo-researcher", "brief": map[string]any{"goal": "look", "done_when": []any{"seen"}}, "after_workers": []any{"producer"}},
	} {
		_, err := f.start(t, "start-"+args["name"].(string), args)
		testutil.FailErr(t, "start", err)
	}
	w, err := f.records.Resolve(t.Context(), f.coord, "target")
	testutil.FailErr(t, "resolve", err)
	tx, err := f.db.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin", err)
	stop, err := f.ops.StopTx(t.Context(), tx, f.coord, workerrecords.Op{ID: "stop"}, w.ID, "not needed")
	testutil.FailErr(t, "record the stop", err)
	testutil.FailErr(t, "commit", tx.Commit())
	if !stop.Withdrawn || stop.JobID == "" {
		t.Fatalf("stop = %+v", stop)
	}
	_, err = NewSQLServices(f.db, 1).Queue.RecoverExpiredClaims(t.Context())
	testutil.FailErr(t, "recover after restart", err)
	w, err = f.records.Worker(t.Context(), f.coord, w.ID)
	testutil.FailErr(t, "worker", err)
	if w.ClosedAt == "" || w.ClosedReason != "not needed" {
		t.Fatalf("withdrawn worker = %+v", w)
	}
}

// A request with the shape of a stop but no matching operation cannot
// silently pass approval or reach the worker.
func TestUnknownWorkerOperationIsRefused(t *testing.T) {
	f := newRowsFixture(t)
	request := recordrelations.WriteRequest{
		Relation: recordrelations.Workers, Service: workersService, Settles: recordrelations.SettleCommit,
		Op: recordrelations.RequestUpdate, Operation: "workers.unrecognized",
		Columns: []string{"stop"}, Before: map[string]any{"worker_id": f.workerID}, Values: map[string]any{"stop": "requested"},
	}
	refused := func(err error) {
		t.Helper()
		var invalid *recordrelations.RequestInvalidError
		if !errors.As(err, &invalid) || invalid.Reason != string(recordrelations.ReasonUnknownOperation) {
			t.Fatalf("unknown worker operation: %v", err)
		}
	}
	_, err := f.rows.Act(request)
	refused(err)
	c := f.store().Begin("coord", "unknown", "coordinator")
	p, err := c.Propose(t.Context(), "op", []recordrelations.WriteRequest{request}, f.admission("unknown"))
	if err == nil {
		_, err = c.Commit(t.Context(), p)
	}
	refused(err)
}

// A changed results_ahead changes that value and nothing else of the worker.
func TestUpdatedResultsAheadStartsAndStopsNothing(t *testing.T) {
	f := newRowsFixture(t)
	before, err := f.records.Worker(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "worker", err)
	jobs := countJobs(t, f.db)
	c := f.store().Begin("coord", "call", "coordinator")
	p, err := c.Propose(t.Context(), "op", []recordrelations.WriteRequest{workerRequest(t, "workers.results_ahead", recordrelations.WriteRequest{
		Op: recordrelations.RequestUpdate, Columns: []string{"results_ahead"},
		Before: map[string]any{"worker_id": f.workerID, "results_ahead": before.ResultsAhead}, Values: map[string]any{"results_ahead": before.ResultsAhead + 4},
	})}, f.admission("call"))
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

// A folder without Git or without a commit has no base. A base that cannot be
// read is not the same: nothing starts.
func TestAWorkerStartsFromAKnownCommitOrNone(t *testing.T) {
	broken := errors.New("disk error")
	for name, tc := range map[string]struct{ read, want error }{
		"no repository": {git.ErrNotRepository, nil},
		"no commit":     {git.ErrRefNotFound, nil},
		"unreadable":    {broken, broken},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRowsFixture(t)
			f.headErr = tc.read
			c, p, err := f.propose(t, "call", map[string]any{"agent_type": "repo-researcher", "brief": `{"goal":"look","done_when":["seen"]}`})
			if err == nil {
				_, err = c.Commit(t.Context(), p)
			}
			if !errors.Is(err, tc.want) || (countJobs(t, f.db) == 1) != (tc.want == nil) {
				t.Fatalf("start: %v, %d jobs", err, countJobs(t, f.db))
			}
		})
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
	var seen []int
	f.guard = func(earlier []api.WorkerTask) error {
		seen = append(seen, len(earlier))
		return nil
	}
	row := map[string]any{"agent_type": "implementer", "brief": `{"goal":"change","done_when":["done"]}`}
	f.asked = func() {}
	c, p, err := f.propose(t, "call", row, row, row)
	testutil.FailErr(t, "propose", err)
	_, err = c.Commit(t.Context(), p)
	testutil.FailErr(t, "commit", err)
	if !slices.Equal(seen, []int{0, 1, 2, 0, 1, 2}) {
		t.Fatalf("earlier scopes %v", seen)
	}
}

// A person may take any time to approve a commit. Whatever has changed in the
// meantime does to the start what it does to one that is asked for afterwards:
// it is refused alike, or it starts the same worker.
func TestAStartIsWhatHoldsAfterItsApproval(t *testing.T) {
	brief := map[string]any{"goal": "look", "done_when": []any{"seen"}}
	planned := workerrecords.WorkerSpec{
		Name: "planned", AgentType: "repo-researcher", ScopeMode: workerrecords.ScopeRead, BlueprintPath: "plan.md", WorkflowWorkID: "leg-1",
		Charter: api.WorkerTaskCharter{Goal: "look", DoneWhen: []string{"seen"}},
	}
	plan := func(t *testing.T, f *rowsFixture) {
		t.Helper()
		_, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "plan"}, planned)
		testutil.FailErr(t, "plan a worker", err)
	}
	for name, c := range map[string]struct {
		args           map[string]any
		before, change func(*testing.T, *rowsFixture)
		starts         bool
	}{
		"the folders are removed": {
			args:   map[string]any{"agent_type": "repo-researcher", "brief": brief},
			change: func(_ *testing.T, f *rowsFixture) { f.noFolders = true },
		},
		"another commit is checked out": {
			args:   map[string]any{"agent_type": "repo-researcher", "brief": brief},
			change: func(_ *testing.T, f *rowsFixture) { f.head = "second" },
			starts: true,
		},
		"the plan is rewritten": {
			args:   map[string]any{"workflow_work_id": "leg-1"},
			before: plan,
			change: func(t *testing.T, f *rowsFixture) {
				w, err := f.records.Resolve(t.Context(), f.coord, "planned")
				testutil.FailErr(t, "planned worker", err)
				_, err = f.records.SetCharter(t.Context(), f.coord, workerrecords.Op{ID: "replan"}, w.ID, api.WorkerTaskCharter{Goal: "look elsewhere", DoneWhen: []string{"seen"}})
				testutil.FailErr(t, "change the plan", err)
			},
			starts: true,
		},
		"web search is turned off": {
			args:   map[string]any{"agent_type": "web-researcher", "brief": brief},
			change: func(_ *testing.T, f *rowsFixture) { f.webOff = true },
		},
		"the plan's approval is withdrawn": {
			args:   map[string]any{"workflow_work_id": "leg-1"},
			before: plan,
			change: func(_ *testing.T, f *rowsFixture) { f.planWithdrawn = true },
		},
		"the planned work is started": {
			args:   map[string]any{"workflow_work_id": "leg-1"},
			before: plan,
			change: func(t *testing.T, f *rowsFixture) {
				_, err := f.start(t, "other", map[string]any{"workflow_work_id": "leg-1"})
				testutil.FailErr(t, "start the planned work", err)
			},
		},
		"the result to review is rejected": {
			args:   map[string]any{"agent_type": "repo-researcher", "review_of": "result-job-1", "brief": brief},
			before: func(t *testing.T, f *rowsFixture) { f.deliverWith(t, "job-1", "cp-1") },
			change: func(t *testing.T, f *rowsFixture) {
				_, err := f.db.ExecContext(t.Context(), `INSERT INTO worker_result_dispositions(result_id, worker_id, change_state, change_operation_id, changed_at) VALUES ('result-job-1', ?, 'rejected', 'reject-1', '2026-01-02T03:04:05Z')
					ON CONFLICT(result_id) DO UPDATE SET change_state = excluded.change_state, change_operation_id = excluded.change_operation_id, changed_at = excluded.changed_at`, f.workerID)
				testutil.FailErr(t, "reject the result", err)
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			before, after := newRowsFixture(t), newRowsFixture(t)
			if c.before != nil {
				c.before(t, before)
				c.before(t, after)
			}
			c.change(t, after)
			var jobs int
			before.asked = func() {
				c.change(t, before)
				jobs = countJobs(t, before.db)
			}
			write := func(f *rowsFixture) error {
				call, p, err := f.propose(t, "call", rowOf(t, c.args))
				if err == nil {
					_, err = call.Commit(t.Context(), p)
				}
				return err
			}
			wantErr, gotErr := write(after), write(before)
			if c.starts {
				testutil.FailErr(t, "asked afterwards", wantErr)
				testutil.FailErr(t, "asked before", gotErr)
				if want, got := after.started(t), before.started(t); len(got) == 0 || !slices.Equal(want, got) {
					t.Fatalf("asked before %s\nasked afterwards %s", strings.Join(got, "\n"), strings.Join(want, "\n"))
				}
				return
			}
			sameRefusal(t, c.args, wantErr, gotErr)
			if n := countJobs(t, before.db); n != jobs {
				t.Fatalf("a refused row left %d jobs, want %d", n, jobs)
			}
		})
	}
}

// Copied text is marked as such wherever its worker goes: on the worker, new or
// planned, and on the session that is given the text.
func TestCopiedTextKeepsItsOriginWithTheWorker(t *testing.T) {
	brief := map[string]any{"goal": "look", "done_when": []any{"seen"}}
	for name, args := range map[string]map[string]any{
		"new":     {"agent_type": "repo-researcher", "brief": brief},
		"planned": {"workflow_work_id": "leg-1", "brief": brief},
	} {
		for _, copied := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%t", name, copied), func(t *testing.T) {
				f := newRowsFixture(t)
				_, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "plan"}, workerrecords.WorkerSpec{
					Name: "planned", AgentType: "repo-researcher", ScopeMode: workerrecords.ScopeRead, BlueprintPath: "plan.md", WorkflowWorkID: "leg-1",
					Charter: api.WorkerTaskCharter{Goal: "look", DoneWhen: []string{"seen"}},
				})
				testutil.FailErr(t, "plan a worker", err)
				f.copied = copied
				c, p, err := f.propose(t, "call", rowOf(t, args))
				testutil.FailErr(t, "propose", err)
				commit, err := c.Commit(t.Context(), p)
				testutil.FailErr(t, "commit", err)
				testutil.FailErr(t, "start", commit.Err())

				var spawned api.SpawnChildRequest
				runner := &fakePromptRunner{spawnChild: func(_ context.Context, parent string, req api.SpawnChildRequest) (*api.Session, error) {
					spawned = req
					return &api.Session{ID: "child-1", ParentSessionID: parent}, nil
				}}
				exec := newTestWorkerExecutor(t, runner)
				exec.SettlementRounds = f.records
				_, err = exec.Execute(t.Context(), api.WorkerTask{ID: commit.CommitOutcome.Rows[0].JobID, ParentSessionID: "coord", AgentType: "repo-researcher", Prompt: "look"}, WorkerRunContext{ProjectDir: f.root})
				testutil.FailErr(t, "run the round", err)
				if spawned.Copied != copied {
					t.Fatalf("the worker's session is given copied = %t, want %t", spawned.Copied, copied)
				}
			})
		}
	}
}

// The reason of a stop is text of the worker too.
func TestACopiedStopReasonKeepsItsOrigin(t *testing.T) {
	for _, copied := range []bool{false, true} {
		for _, reason := range []string{"", "not needed"} {
			t.Run(fmt.Sprintf("%t/%s", copied, reason), func(t *testing.T) {
				f := newRowsFixture(t)
				_, err := f.start(t, "start", map[string]any{"name": "target", "agent_type": "repo-researcher", "brief": map[string]any{"goal": "look", "done_when": []any{"seen"}}})
				testutil.FailErr(t, "start", err)
				f.copied = copied
				testutil.FailErr(t, "stop", f.stopRow(t, "stop", "target", reason))
				w, err := f.records.Resolve(t.Context(), f.coord, "target")
				testutil.FailErr(t, "worker", err)
				if want := copied && reason != ""; w.TextCopied != want {
					t.Fatalf("the worker holds copied text = %t, want %t", w.TextCopied, want)
				}
			})
		}
	}
}

// What the host checks before new work also judges a row again at its commit.
func TestTheGuardJudgesAStartAgainAtItsCommit(t *testing.T) {
	f := newRowsFixture(t)
	f.asked = func() {
		f.guard = func([]api.WorkerTask) error {
			return &toolrejection.ToolReject{Code: policycode.SessionAskModeActive}
		}
	}
	_, _, err := f.propose(t, "call", map[string]any{"agent_type": "repo-researcher", "brief": `{"goal":"look","done_when":["seen"]}`})
	var refused *recordrelations.RequestRefusedError
	if !errors.As(err, &refused) || refused.Code != policycode.SessionAskModeActive || countJobs(t, f.db) != 0 {
		t.Fatalf("start after the guard changed: %v, %d jobs", err, countJobs(t, f.db))
	}
}

// A column left out arrives as not given: a new worker derives its name and
// default results_ahead, and a planned worker keeps its planned results_ahead
// unless the row gives one.
func TestARowPreparesOnlyWhatItGives(t *testing.T) {
	brief := map[string]any{"goal": "look", "done_when": []any{"seen"}}
	plannedAhead := int64(3)
	planWorker := func(t *testing.T, f *rowsFixture) {
		t.Helper()
		_, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "plan"}, workerrecords.WorkerSpec{
			Name: "planned", AgentType: "repo-researcher", ScopeMode: workerrecords.ScopeRead,
			BlueprintPath: "plan.md", WorkflowWorkID: "leg-1", ResultsAhead: &plannedAhead, Files: []string{"plan.go"},
			Charter: api.WorkerTaskCharter{Goal: "look", DoneWhen: []string{"seen"}},
		})
		testutil.FailErr(t, "plan worker", err)
	}
	cases := []struct {
		name    string
		planned bool
		args    map[string]any
		columns []string
	}{
		{
			name:    "unnamed new worker",
			args:    map[string]any{"agent_type": "repo-researcher", "brief": brief},
			columns: []string{"agent_type", "brief"},
		},
		{
			name:    "named new worker",
			args:    map[string]any{"name": "scout", "agent_type": "repo-researcher", "brief": brief},
			columns: []string{"name", "agent_type", "brief"},
		},
		{
			name:    "planned worker keeps results_ahead",
			planned: true,
			args:    map[string]any{"workflow_work_id": "leg-1"},
			columns: []string{"workflow_work_id"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRowsFixture(t)
			if tc.planned {
				planWorker(t, f)
			}
			rowValues := rowOf(t, tc.args)
			// Simulate omitted NOT NULL host-defaulted columns arriving as nil.
			if _, ok := rowValues["name"]; !ok {
				rowValues["name"] = nil
			}
			if _, ok := rowValues["results_ahead"]; !ok {
				rowValues["results_ahead"] = nil
			}
			req := workerRequest(t, "workers.insert", recordrelations.WriteRequest{
				Op: recordrelations.RequestInsert, Position: 1, Columns: tc.columns, Values: rowValues,
			})
			act, err := f.store().Act(req)
			testutil.FailErr(t, "Act", err)
			if !reflect.DeepEqual(act.Args, tc.args) {
				t.Fatalf("Act = %#v, want %#v", act.Args, tc.args)
			}
			preparer := WorkerRowPreparer{Rows: f.rows, Tool: f.toolContext("call")}
			fromRow, err := preparer.prepare(t.Context(), recordcommits.Commit{SessionID: "coord", OperationID: "op", Position: 1}, req, nil)
			testutil.FailErr(t, "prepare from row", err)
			if wantName, _ := tc.args["name"].(string); !tc.planned && (fromRow.New.ResultsAhead != nil || fromRow.New.Name == "" || wantName != "" && fromRow.New.Name != wantName) {
				t.Fatalf("new worker = %+v", fromRow.New)
			}
			if tc.planned {
				if fromRow.Planned == nil || fromRow.Planned.ResultsAhead != nil {
					t.Fatalf("planned start overwrote results_ahead: %+v", fromRow.Planned)
				}
			}
		})
	}

	t.Run("planned work is judged by its agent", func(t *testing.T) {
		f := newRowsFixture(t)
		planWorker(t, f)
		refused := errors.New("this agent may not start here")
		var judged []any
		f.rows.guard.Rules = func(_ context.Context, _ string, op recordrelations.WriteOperation, row map[string]any) error {
			judged = append(judged, op.ID, row["agent_type"])
			return refused
		}
		row := workerRequest(t, "workers.insert", recordrelations.WriteRequest{Op: recordrelations.RequestInsert, Position: 1, Values: rowOf(t, map[string]any{"workflow_work_id": "leg-1"})})
		_, err := WorkerRowPreparer{Rows: f.rows, Tool: f.toolContext("call")}.prepare(t.Context(), recordcommits.Commit{SessionID: "coord", OperationID: "op", Position: 1}, row, nil)
		if !errors.Is(err, refused) || !slices.Equal(judged, []any{"workers.insert", "repo-researcher"}) {
			t.Errorf("prepare = %v, judged %v", err, judged)
		}
	})

	for _, tc := range []struct {
		name  string
		files any
		field string
		want  []string
	}{
		{"omitted", nil, "", []string{"plan.go"}},
		{"empty", []any{}, "", []string{}},
		{"supplied", []any{" other.go "}, "", []string{"other.go"}},
		{"null", nil, "files", nil},
		{"typed null", []any(nil), "files", nil},
		{"object", map[string]any{}, "files", nil},
		{"mixed", []any{"other.go", 42}, "files[1]", nil},
		{"blank", []any{"  "}, "files[0]", nil},
		{"empty path", []any{""}, "files[0]", nil},
	} {
		t.Run("files "+tc.name, func(t *testing.T) {
			f := newRowsFixture(t)
			planWorker(t, f)
			args := map[string]any{"workflow_work_id": "leg-1"}
			if tc.files != nil || tc.field != "" {
				args["files"] = tc.files
			}
			preparer := WorkerRowPreparer{Rows: f.rows, Tool: f.toolContext("files")}
			row := workerRequest(t, "workers.insert", recordrelations.WriteRequest{Op: recordrelations.RequestInsert, Position: 1, Values: rowOf(t, args)})
			start, err := preparer.prepare(t.Context(), recordcommits.Commit{SessionID: "coord", OperationID: "op", Position: 1}, row, nil)
			if tc.field != "" {
				reject := toolrejection.AsToolReject(err)
				if reject == nil || reject.Code != policycode.ToolArgsInvalid || reject.Data["field"] != tc.field {
					t.Fatalf("got %+v, want refusal at %s", err, tc.field)
				}
				return
			}
			testutil.FailErr(t, "prepare", err)
			if !slices.Equal(start.Task.Files, tc.want) {
				t.Fatalf("files %v, want %v", start.Task.Files, tc.want)
			}
			c, proposal, err := f.propose(t, "planned", rowOf(t, args))
			testutil.FailErr(t, "propose planned start", err)
			pending, err := c.Prepare(t.Context(), proposal, "root", 1)
			testutil.FailErr(t, "prepare planned start", err)
			pending.Release()
			testutil.FailErr(t, "recover planned start", f.store().Recover(t.Context(), "coord"))
			queue := NewSQLServices(f.db, 1).Queue
			SetSettlementContinuation(queue, workerrecords.New(f.db), func(_ context.Context, req SettlementAdmissionRequest) (workerstate.NextRefusal, error) {
				if !slices.Equal(req.WritePaths, []string{"plan.go"}) {
					t.Errorf("settlement admission saw paths %v", req.WritePaths)
				}
				return workerstate.NextRefusal{}, nil
			})
			stored, ok, err := queue.reads.ReadTask(t.Context(), latestJob(t, f.db))
			testutil.FailErr(t, "read recovered job", err)
			if !ok || !slices.Equal(stored.Files, tc.want) || !slices.Equal(stored.EffectiveScope().Paths, []string{"plan.go"}) {
				t.Fatalf("recovered job %+v, want files %v and planned paths", stored, tc.want)
			}
			claimed, err := queue.ClaimNext(t.Context(), ClaimRequest{ProjectID: stored.ProjectID, ClaimedBy: "test", ExecutionTarget: stored.ExecutionTarget})
			testutil.FailErr(t, "claim recovered job", err)
			res := api.WorkerResult{
				Status: string(api.WorkerSummaryStatusPartial), Provenance: api.WorkerResultProvenanceCompleteLeg,
				CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial", Brief: "part one"},
			}
			comp, err := queue.store.CompleteJob(t.Context(), deliveryPending, claimed.ID, res, claimed.ClaimToken, "", "", "", "")
			testutil.FailErr(t, "complete first part", err)
			next, ok, err := NewSQLServices(f.db, 1).Queue.reads.ReadTask(t.Context(), comp.NextJobID)
			testutil.FailErr(t, "read continuation", err)
			if !ok || comp.NextJobID != NextRoundJobID(stored.ID) {
				t.Fatalf("no continuation: %+v", comp)
			}
			if !slices.Equal(next.Files, tc.want) || !slices.Equal(next.EffectiveScope().Paths, []string{"plan.go"}) {
				t.Fatalf("continuation %+v, want files %v and planned paths", next, tc.want)
			}
		})
	}

	// Explicit results_ahead on a planned worker row is preserved in both Act
	// and prepare; invalid or negative values are refused.
	t.Run("explicit and invalid results_ahead", func(t *testing.T) {
		f := newRowsFixture(t)
		planWorker(t, f)
		req := workerRequest(t, "workers.insert", recordrelations.WriteRequest{
			Op: recordrelations.RequestInsert, Position: 1, Columns: []string{"workflow_work_id", "results_ahead"},
			Values: map[string]any{"workflow_work_id": "leg-1", "name": nil, "results_ahead": int64(5)},
		})
		act, err := f.rows.Act(req)
		testutil.FailErr(t, "Act explicit results_ahead", err)
		if act.Args["results_ahead"] != int64(5) {
			t.Fatalf("Act results_ahead = %#v, want 5", act.Args["results_ahead"])
		}
		preparer := WorkerRowPreparer{Rows: f.rows, Tool: f.toolContext("call-explicit")}
		fromRow, err := preparer.prepare(t.Context(), recordcommits.Commit{SessionID: "coord", OperationID: "op", Position: 1}, req, nil)
		testutil.FailErr(t, "prepare explicit results_ahead", err)
		if fromRow.Planned == nil || fromRow.Planned.ResultsAhead == nil || *fromRow.Planned.ResultsAhead != 5 {
			t.Fatalf("planned results_ahead = %+v, want 5", fromRow.Planned)
		}
		for _, bad := range []any{int64(-1), "five"} {
			badReq := req
			badReq.Values = map[string]any{"workflow_work_id": "leg-1", "results_ahead": bad}
			if _, err := preparer.prepare(t.Context(), recordcommits.Commit{SessionID: "coord", OperationID: "op", Position: 1}, badReq, nil); !errors.Is(err, workerrecords.ErrInvalidResultsAhead) {
				t.Fatalf("prepare(%v) = %v, want ErrInvalidResultsAhead", bad, err)
			}
		}
	})
}

// A bad stop cannot ask for approval or become an unreasoned stop after
// recovery. Stored requests preserve the SQL storage class.
func TestWorkerRowBinaryStopAtApprovalAndRecovery(t *testing.T) {
	f := newRowsFixture(t)
	ctx := t.Context()
	r := workerRequest(t, "workers.stop", recordrelations.WriteRequest{
		Op: recordrelations.RequestUpdate, Position: 1,
		Columns: []string{"stop", "stop_reason"}, Before: map[string]any{"worker_id": f.workerID, "name": "surveyor"},
		Values: map[string]any{"stop": "requested", "stop_reason": []byte("abc")},
	})
	refused := func(err error) {
		t.Helper()
		var rejection *recordrelations.RequestRefusedError
		if !errors.As(err, &rejection) || rejection.Code != policycode.ToolArgsInvalid || rejection.Data["field"] != "stop_reason" || rejection.Position != 1 {
			t.Fatalf("invalid stop reason: %v", err)
		}
	}
	f.asked = func() { t.Fatal("asked to approve a malformed stop") }
	call := f.store().Begin("coord", "stop", "coordinator")
	_, err := call.Propose(ctx, "stop", []recordrelations.WriteRequest{r}, f.admission("stop"))
	refused(err)
	_, err = f.rows.Act(r)
	refused(err)

	encoded, err := recordrelations.EncodeRequests([]recordrelations.WriteRequest{r})
	testutil.FailErr(t, "store", err)
	stored, err := recordrelations.DecodeRequests(encoded)
	testutil.FailErr(t, "restore", err)
	tx, err := f.db.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin", err)
	defer func() { testutil.FailErr(t, "roll back", tx.Rollback()) }()
	_, err = f.rows.Apply(ctx, tx, recordcommits.Commit{SessionID: "coord", OperationID: "stop"}, stored)
	refused(err)
}

func TestContinuationPreservesJobFilesApartFromScope(t *testing.T) {
	for _, tc := range []struct {
		name, plan, job string
		want            []string
	}{
		{"explicit", `["plan.go"]`, `["chosen.go"]`, []string{"chosen.go"}},
		{"empty", `["plan.go"]`, `[]`, nil},
		{"unplanned", `[]`, `["chosen.go"]`, []string{"chosen.go"}},
		{"planned", `["plan.go"]`, `["plan.go"]`, []string{"plan.go"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWorkerToolsFixture(t)
			f.deliver(t, "job-1")
			_, err := f.db.ExecContext(t.Context(), "UPDATE workers SET files_json=? WHERE id=?", tc.plan, f.workerID)
			testutil.FailErr(t, "plan files", err)
			_, err = f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET files_json=?, scope_json='{"mode":"read","paths":["docs"]}' WHERE id='job-1'`, tc.job)
			testutil.FailErr(t, "job files", err)
			_, err = f.instruct(t, "continue", map[string]any{"worker_id": "surveyor", "text": "go on"})
			testutil.FailErr(t, "continue", err)
			next, ok := NewSQLServices(f.db, 1).Queue.reads.Get(latestJob(t, f.db))
			if !ok || next.ID == "job-1" || !slices.Equal(next.Files, tc.want) || !slices.Equal(next.EffectiveScope().Paths, []string{"docs"}) {
				t.Fatalf("continuation %+v, want files %v and docs scope", next, tc.want)
			}
		})
	}
}

func TestInstructionStopsOnUnreadablePriorJob(t *testing.T) {
	f := newWorkerToolsFixture(t)
	f.deliver(t, "job-1")
	f.rowHost.Rounds.Tasks = &failingReads{WorkerTasks: f.queue.reads, failures: 1}
	_, err := f.instruct(t, "continue", map[string]any{"worker_id": "surveyor", "text": "go on"})
	if !errors.Is(err, errJobUnreadable) || latestJob(t, f.db) != "job-1" {
		t.Fatalf("instruction with an unreadable last job: %v", err)
	}
	var count int
	testutil.FailErr(t, "count jobs", f.db.QueryRowContext(t.Context(), "SELECT count(*) FROM worker_jobs").Scan(&count))
	if count != 1 {
		t.Fatalf("failed read left %d jobs", count)
	}
}

func TestWorkerStartRefusesMissingFileAndNamesScratch(t *testing.T) {
	f := newRowsFixture(t)
	scratchDir := t.TempDir()
	otherRoot := t.TempDir()
	testutil.FailErr(t, "write scratch file", os.WriteFile(filepath.Join(scratchDir, "seating.md"), []byte("seats"), 0o644))
	testutil.FailErr(t, "write other root file", os.WriteFile(filepath.Join(otherRoot, "spec.md"), []byte("spec"), 0o644))
	testutil.FailErr(t, "write project file", os.WriteFile(filepath.Join(f.root, "present.go"), []byte("package main"), 0o644))

	prepareWithFiles := func(files []any) error {
		tc := f.toolContext("missing-file")
		tc.Host.SessionScratchDir = scratchDir
		tc.Source.Roots = append(tc.Source.Roots, projectroot.RootRef{ID: "docs-id", Label: "docs", Path: otherRoot})
		preparer := WorkerRowPreparer{Rows: f.rows, Tool: tc}
		row := workerRequest(t, "workers.insert", recordrelations.WriteRequest{
			Op:       recordrelations.RequestInsert,
			Position: 1,
			Values: rowOf(t, map[string]any{
				"name":       "reader",
				"agent_type": "repo-researcher",
				"scope":      map[string]any{"mode": "read"},
				"files":      files,
				"brief":      map[string]any{"goal": "Read the file", "done_when": []any{"File read"}},
			}),
		})
		_, err := preparer.prepare(t.Context(), recordcommits.Commit{SessionID: "coord", OperationID: "op", Position: 1}, row, nil)
		return err
	}

	t.Run("missing_in_project_found_in_scratch", func(t *testing.T) {
		err := prepareWithFiles([]any{"seating.md"})
		rej := toolrejection.AsToolReject(err)
		if rej == nil || rej.Code != policycode.ToolArgsInvalid || rej.Data["field"] != "files" {
			t.Fatalf("got %v, want TOOL_ARGS_INVALID at files", err)
		}
		reason, _ := rej.Data["reason"].(string)
		if !strings.Contains(reason, "$scratch") || !strings.Contains(reason, "$scratch/seating.md") {
			t.Fatalf("reason = %q, want $scratch/seating.md named", reason)
		}
	})

	t.Run("missing_in_project_found_in_other_root", func(t *testing.T) {
		err := prepareWithFiles([]any{"spec.md"})
		rej := toolrejection.AsToolReject(err)
		if rej == nil || rej.Code != policycode.ToolArgsInvalid || rej.Data["field"] != "files" {
			t.Fatalf("got %v, want TOOL_ARGS_INVALID at files", err)
		}
		reason, _ := rej.Data["reason"].(string)
		if !strings.Contains(reason, "@docs/spec.md") {
			t.Fatalf("reason = %q, want @docs/spec.md named", reason)
		}
	})

	t.Run("missing_everywhere", func(t *testing.T) {
		err := prepareWithFiles([]any{"nowhere.md"})
		rej := toolrejection.AsToolReject(err)
		if rej == nil || rej.Code != policycode.ToolArgsInvalid || rej.Data["field"] != "files" {
			t.Fatalf("got %v, want TOOL_ARGS_INVALID at files", err)
		}
		reason, _ := rej.Data["reason"].(string)
		if !strings.Contains(reason, "does not exist in the project") {
			t.Fatalf("reason = %q, want missing file message", reason)
		}
	})

	t.Run("present_in_project_accepted", func(t *testing.T) {
		testutil.FailErr(t, "prepare with existing project file", prepareWithFiles([]any{"present.go"}))
	})

	t.Run("scratch_handover_path_accepted", func(t *testing.T) {
		testutil.FailErr(t, "prepare with $scratch path", prepareWithFiles([]any{"$scratch/seating.md"}))
	})
}

func TestCheckStartFilesExistPolicyAndResolver(t *testing.T) {
	parentDir := t.TempDir()
	rootDir := filepath.Join(parentDir, "project")
	otherRoot := filepath.Join(parentDir, "docs")
	scratchDir := filepath.Join(parentDir, "scratch")
	outsideExists := filepath.Join(parentDir, "outside-exists.txt")
	outsideMissing := filepath.Join(parentDir, "outside-missing.txt")
	for _, dir := range []string{rootDir, otherRoot, scratchDir} {
		testutil.FailErr(t, "mkdir", os.MkdirAll(dir, 0o755))
	}
	testutil.FailErr(t, "write outside", os.WriteFile(outsideExists, []byte("secret"), 0o644))
	testutil.FailErr(t, "write scratch", os.WriteFile(filepath.Join(scratchDir, "seating.md"), []byte("seats"), 0o644))
	testutil.FailErr(t, "write docs", os.WriteFile(filepath.Join(otherRoot, "spec.md"), []byte("spec"), 0o644))
	testutil.FailErr(t, "write present", os.WriteFile(filepath.Join(rootDir, "present.go"), []byte("package main"), 0o644))

	home := project.ProjectScope{
		ProjectID:       "p1",
		WorkspaceRootID: "root-id",
		WorkspacePath:   rootDir,
		HasRoots:        true,
		Roots: []projectroot.RootRef{
			{ID: "root-id", Label: "project", Path: rootDir, IsPrimary: true},
			{ID: "docs-id", Label: "docs", Path: otherRoot},
		},
	}
	var tctx tools.ToolContext
	tctx.Host.SessionScratchDir = scratchDir

	for _, tc := range []struct {
		name           string
		task           api.WorkerTask
		reviewOf       string
		workflowWorkID string
		wantRefused    bool
	}{
		{
			name:        "write_worker_allows_missing_even_when_in_scratch",
			task:        api.WorkerTask{Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}, Files: []string{"seating.md"}},
			wantRefused: false,
		},
		{
			name:        "after_workers_allows_missing",
			task:        api.WorkerTask{Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, AfterWorkers: []string{"job-1"}, Files: []string{"seating.md"}},
			wantRefused: false,
		},
		{
			name:        "base_result_allows_missing",
			task:        api.WorkerTask{Scope: &api.TaskScope{Mode: api.TaskScopeModeRead, BaseOverlayID: "job-base"}, Files: []string{"seating.md"}},
			wantRefused: false,
		},
		{
			name:        "review_of_allows_missing",
			task:        api.WorkerTask{Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, Files: []string{"seating.md"}},
			reviewOf:    "result-1",
			wantRefused: false,
		},
		{
			name:           "planned_leg_allows_missing",
			task:           api.WorkerTask{Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, Files: []string{"seating.md"}},
			workflowWorkID: "leg-1",
			wantRefused:    false,
		},
		{
			name:        "escaping_relative_existing_not_statd",
			task:        api.WorkerTask{Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, Files: []string{"../outside-exists.txt"}},
			wantRefused: false,
		},
		{
			name:        "escaping_relative_missing_not_statd",
			task:        api.WorkerTask{Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, Files: []string{"../outside-missing.txt"}},
			wantRefused: false,
		},
		{
			name:        "escaping_label_existing_not_statd",
			task:        api.WorkerTask{Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, Files: []string{"@docs/../outside-exists.txt"}},
			wantRefused: false,
		},
		{
			name:        "escaping_label_missing_not_statd",
			task:        api.WorkerTask{Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, Files: []string{"@docs/../outside-missing.txt"}},
			wantRefused: false,
		},
		{
			name:        "absolute_outside_existing_not_statd",
			task:        api.WorkerTask{Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, Files: []string{outsideExists}},
			wantRefused: false,
		},
		{
			name:        "absolute_outside_missing_not_statd",
			task:        api.WorkerTask{Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, Files: []string{outsideMissing}},
			wantRefused: false,
		},
		{
			name:        "absolute_inside_root_present_not_double_joined",
			task:        api.WorkerTask{Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, Files: []string{filepath.Join(rootDir, "present.go")}},
			wantRefused: false,
		},
		{
			name:        "absolute_inside_root_missing_refused",
			task:        api.WorkerTask{Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, Files: []string{filepath.Join(rootDir, "missing.go")}},
			wantRefused: true,
		},
		{
			name:        "label_present_accepted",
			task:        api.WorkerTask{Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, Files: []string{"@docs/spec.md"}},
			wantRefused: false,
		},
		{
			name:        "label_missing_refused",
			task:        api.WorkerTask{Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, Files: []string{"@docs/absent.md"}},
			wantRefused: true,
		},
		{
			name:        "non_not_exist_stat_error_not_reported_missing",
			task:        api.WorkerTask{Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, Files: []string{"present.go/child.txt"}},
			wantRefused: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkStartFilesExist(tctx, home, &tc.task, tc.reviewOf, tc.workflowWorkID)
			rej := toolrejection.AsToolReject(err)
			if tc.wantRefused {
				if rej == nil || rej.Code != policycode.ToolArgsInvalid || rej.Data["field"] != "files" {
					t.Fatalf("got %v, want TOOL_ARGS_INVALID at files", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("got %v, want accepted", err)
			}
		})
	}
}
