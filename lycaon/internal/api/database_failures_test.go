package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/session/workerresults"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// databaseRequest is one request and the status a healthy host gives it.
type databaseRequest struct {
	operation, name, query string
	body                   any
	healthy                int
}

// databaseFault breaks something beneath the database routes. It returns the
// context to send the request with.
type databaseFault struct {
	name  string
	apply func(*testing.T, *workerHistoryTestEnv) context.Context
	// chat means that the chat itself cannot be loaded, which these routes
	// answer like every other route of a chat.
	chat bool
}

// databaseOperations are the published operations on a chat's databases.
func databaseOperations(t *testing.T) map[string]generatedOperation {
	t.Helper()
	found := map[string]generatedOperation{}
	for _, operation := range allGeneratedOperations {
		rest, ok := strings.CutPrefix(operation.Path, "/v1/sessions/{id}/")
		group, _, _ := strings.Cut(rest, "/")
		if ok && (group == "databases" || group == "archives" || group == "investigations") {
			found[operation.ID] = operation
		}
	}
	return found
}

func sendDatabaseRequest(t *testing.T, ctx context.Context, e *workerHistoryTestEnv, op generatedOperation, request databaseRequest) *httptest.ResponseRecorder {
	t.Helper()
	path := strings.ReplaceAll(op.Path, "{id}", e.sessionID) + request.query
	req := newAuthedRequest(op.Method, path, nil)
	if request.body != nil {
		data, err := json.Marshal(request.body)
		testutil.FailErr(t, "encode", err)
		req = newAuthedRequest(op.Method, path, bytes.NewReader(data))
	}
	w := httptest.NewRecorder()
	e.srv.ServeHTTP(w, req.WithContext(ctx))
	return w
}

// databaseRequests prepares one environment and a request for every published
// operation, each valid against its current state.
func databaseRequests(t *testing.T) (*workerHistoryTestEnv, []databaseRequest) {
	t.Helper()
	e, root, exec := databaseFixture(t)
	id, err := e.queue.EnqueueWithProjectID(t.Context(), e.projectID, wire.WorkerTask{ParentSessionID: e.sessionID, AgentType: "implementer", Brief: "review", Prompt: "review", ExecutionTarget: wire.ExecutionTargetLocal})
	testutil.FailErr(t, "enqueue", err)
	_, err = e.queue.ClaimNext(t.Context(), worker.ClaimRequest{ClaimedBy: "runner", ExecutionTarget: wire.ExecutionTargetLocal})
	testutil.FailErr(t, "claim", err)
	testutil.FailErr(t, "bind worker", e.queue.SetChildSessionID(t.Context(), id, e.childID))
	_, err = exec(e.childID, "CREATE TABLE draft(i)", false)
	testutil.FailErr(t, "seed worker", err)
	_, err = exec(e.sessionID, "UPDATE tasks SET i=43", false)
	testutil.FailErr(t, "second generation", err)
	if _, err := exec(e.sessionID, "DELETE FROM tasks", true); err == nil {
		t.Fatal("destructive statement ran without review")
	}
	operations := databaseOperations(t)
	read := func(request databaseRequest, into any) {
		t.Helper()
		w := sendDatabaseRequest(t, t.Context(), e, operations[request.operation], request)
		if w.Code != http.StatusOK {
			t.Fatalf("prepare %s: %d %s", request.name, w.Code, w.Body.String())
		}
		testutil.FailErr(t, "decode", json.Unmarshal(w.Body.Bytes(), into))
	}
	list := databaseRequest{operation: "listSessionDatabases", name: "list", healthy: http.StatusOK}
	offers := databaseRequest{operation: "listSessionInvestigations", name: "investigations", query: "?root_id=" + root, healthy: http.StatusOK}
	var databases wire.SessionDatabases
	read(list, &databases)
	var options wire.InvestigationOptions
	read(offers, &options)
	if len(databases.Entries) != 1 || len(databases.Entries[0].Plans) != 1 || len(options.Offers) != 1 {
		t.Fatalf("prepared %+v %+v", databases, options)
	}
	row, plan, offer := databases.Entries[0], databases.Entries[0].Plans[0], options.Offers[0]
	archive := func(action, mode, table, digest string, healthy int) databaseRequest {
		return databaseRequest{operation: "reviewSessionDatabaseArchive", name: action + " " + mode, healthy: healthy, body: wire.DatabaseArchiveRequest{
			Action: action, Mode: mode, RootID: root, Generation: row.Generation, OperationID: uuid.NewString(), Table: table, Digest: digest,
		}}
	}
	restore := archive("restore", "inspect", "", "", http.StatusOK)
	var restored wire.DatabaseArchiveResult
	read(restore, &restored)
	approved := restore.body.(wire.DatabaseArchiveRequest)
	approved.Mode, approved.Digest = "apply", restored.Digest
	transfer := wire.InvestigationTransfer{Action: "copy", Owner: offer.Owner, RootID: root, OperationID: uuid.NewString(), Digest: offer.Digest, Adopt: offer.Adopt, Destination: "copied"}
	check := transfer
	check.Action, check.OperationID = "check", uuid.NewString()
	return e, []databaseRequest{
		list, offers, restore,
		archive("export", "inspect", "tasks", "", http.StatusOK),
		archive("restore", "check", "", strings.Repeat("0", 64), http.StatusBadRequest),
		{operation: "transferSessionInvestigation", name: "check", body: check, healthy: http.StatusBadRequest},
		{operation: "transferSessionInvestigation", name: "copy", body: transfer, healthy: http.StatusOK},
		{operation: "reviewSessionDatabase", name: "authorize", body: wire.DatabaseReviewRequest{RootID: root, ProposalID: plan.ProposalID, Digest: plan.Digest, Action: "authorize"}, healthy: http.StatusOK},
		{operation: "reviewSessionDatabaseArchive", name: "restore apply", body: approved, healthy: http.StatusOK},
	}
}

// moveTable makes every read of one application table fail.
func moveTable(t *testing.T, e *workerHistoryTestEnv, table string) {
	t.Helper()
	_, err := e.sqlDB.ExecContext(t.Context(), "ALTER TABLE "+table+" RENAME TO "+table+"_moved")
	testutil.FailErr(t, "move "+table, err)
	t.Cleanup(func() {
		_, err := e.sqlDB.ExecContext(context.Background(), "ALTER TABLE "+table+"_moved RENAME TO "+table)
		testutil.FailErr(t, "restore "+table, err)
	})
}

// ledgerTables lists the tables of the chat's private ledger.
func ledgerTables(t *testing.T, e *workerHistoryTestEnv, visit func(*sql.DB, []string)) {
	t.Helper()
	found := 0
	testutil.FailErr(t, "find ledger", filepath.WalkDir(e.databases, func(path string, _ os.DirEntry, err error) error {
		if err != nil || filepath.Base(path) != "bindings.sqlite" {
			return err
		}
		ledger, err := sql.Open("sqlite", path)
		testutil.FailErr(t, "open ledger", err)
		defer func() { testutil.FailErr(t, "close ledger", ledger.Close()) }()
		rows, err := ledger.QueryContext(t.Context(), "SELECT name FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name")
		testutil.FailErr(t, "list ledger", err)
		defer func() { _ = rows.Close() }()
		var names []string
		for rows.Next() {
			var name string
			testutil.FailErr(t, "scan", rows.Scan(&name))
			names = append(names, name)
		}
		testutil.FailErr(t, "ledger rows", rows.Err())
		found++
		visit(ledger, names)
		return nil
	}))
	if found == 0 {
		t.Fatal("no session ledger")
	}
}

func dropLedgerTable(table string) databaseFault {
	return databaseFault{name: "ledger " + table, apply: func(t *testing.T, e *workerHistoryTestEnv) context.Context {
		ledgerTables(t, e, func(ledger *sql.DB, _ []string) {
			_, err := ledger.ExecContext(t.Context(), `DROP TABLE IF EXISTS "`+table+`"`)
			testutil.FailErr(t, "drop "+table, err)
		})
		return t.Context()
	}}
}

// A failed store, registry, queue or ledger is never an answer about the
// request. Whatever a route could not read, it does not call the request
// invalid, the database absent or the list complete.
func TestDatabaseRoutesNeverBlameTheRequestForAFailedRead(t *testing.T) {
	faults := []databaseFault{{name: "canceled request", apply: func(t *testing.T, _ *workerHistoryTestEnv) context.Context {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		return ctx
	}}}
	for table, chat := range map[string]bool{"worker_jobs": false, "project_roots": true, "sessions": true} {
		faults = append(faults, databaseFault{name: "store " + table, chat: chat, apply: func(t *testing.T, e *workerHistoryTestEnv) context.Context {
			moveTable(t, e, table)
			return t.Context()
		}})
	}
	sample, requests := databaseRequests(t)
	ledgerTables(t, sample, func(_ *sql.DB, names []string) {
		for _, name := range names {
			seen := false
			for _, fault := range faults {
				seen = seen || fault.name == "ledger "+name
			}
			if !seen {
				faults = append(faults, dropLedgerTable(name))
			}
		}
	})
	operations := databaseOperations(t)
	covered := map[string]bool{}
	for _, request := range requests {
		covered[request.operation] = true
		if got := sendDatabaseRequest(t, t.Context(), sample, operations[request.operation], request); got.Code != request.healthy {
			t.Fatalf("healthy %s = %d %s, want %d", request.name, got.Code, got.Body.String(), request.healthy)
		}
	}
	for id := range operations {
		if !covered[id] {
			t.Errorf("no request exercises %s", id)
		}
	}
	for _, fault := range faults {
		reached := false
		e, requests := databaseRequests(t)
		ctx := fault.apply(t, e)
		for _, request := range requests {
			got := sendDatabaseRequest(t, ctx, e, operations[request.operation], request)
			if ctx.Err() != nil {
				reached = true
				if got.Code != httpio.StatusClientClosedRequest {
					t.Errorf("%s %s: %d %s", fault.name, request.name, got.Code, got.Body.String())
				}
				continue
			}
			var list struct {
				Entries, Offers []json.RawMessage
				Coverage        struct{ Gaps []json.RawMessage }
			}
			if request.body == nil && got.Code == http.StatusOK {
				testutil.FailErr(t, "decode list", json.Unmarshal(got.Body.Bytes(), &list))
				reached = reached || len(list.Coverage.Gaps) > 0
				if len(list.Entries)+len(list.Offers)+len(list.Coverage.Gaps) == 0 {
					t.Errorf("%s %s: a failed read listed nothing", fault.name, request.name)
				}
			}
			if got.Code == request.healthy {
				continue
			}
			reached = true
			var failure wire.ErrorResponse
			testutil.FailErr(t, "decode failure", json.Unmarshal(got.Body.Bytes(), &failure))
			want := routeAnswer{http.StatusServiceUnavailable, wire.ApiErrorCodeDatabaseUnreadable}
			if fault.chat {
				want = routeAnswer{http.StatusInternalServerError, wire.ApiErrorCodeInternalError}
			}
			if (routeAnswer{got.Code, failure.Code}) != want {
				t.Errorf("%s %s: %d %s", fault.name, request.name, got.Code, got.Body.String())
			}
		}
		if !reached {
			t.Errorf("%s changed no answer", fault.name)
		}
	}
}

// lateFault breaks the worker store between two steps of one transfer.
type lateFault struct {
	workerresults.InvestigationAssignments
	listed, publish func()
}

func (f lateFault) InvestigationTasks(ctx context.Context, project, parent string) ([]wire.WorkerTask, error) {
	tasks, err := f.InvestigationAssignments.InvestigationTasks(ctx, project, parent)
	if f.listed != nil {
		f.listed()
	}
	return tasks, err
}

func (f lateFault) TransferInvestigation(ctx context.Context, task wire.WorkerTask, result string, from, to shell.Invocation, a workspace.Assignment) (shell.Result, error) {
	if f.publish != nil {
		f.publish()
	}
	return f.InvestigationAssignments.TransferInvestigation(ctx, task, result, from, to, a)
}

// The worker queue may fail after the transfer was reviewed. The copy did not
// happen, and its answer still says that the host failed, not the request.
func TestInvestigationTransferKeepsALateFailure(t *testing.T) {
	for _, step := range []string{"listed", "publish"} {
		for _, canceled := range []bool{false, true} {
			e, requests := databaseRequests(t)
			ctx, cancel := context.WithCancel(t.Context())
			strike := func() {
				if canceled {
					cancel()
					return
				}
				moveTable(t, e, "worker_jobs")
			}
			late := lateFault{InvestigationAssignments: e.investigations}
			if step == "publish" {
				late.publish = strike
			} else {
				late.listed = strike
			}
			e.srv.Admin.SessionAdmin.Lifecycle.Sessions.Workers.Cards.SetInvestigations(late)
			for _, request := range requests {
				if request.name != "copy" {
					continue
				}
				got := sendDatabaseRequest(t, ctx, e, databaseOperations(t)[request.operation], request)
				if canceled && got.Code != httpio.StatusClientClosedRequest || !canceled && got.Code < http.StatusInternalServerError {
					t.Errorf("%s canceled=%t: %d %s", step, canceled, got.Code, got.Body.String())
				}
			}
			cancel()
		}
	}
}

// A restore that this database cannot give is an answer about the request,
// not a failure of the host.
func TestDatabaseRestoreRefusalIsNotAHostFailure(t *testing.T) {
	const kept = "CREATE TABLE parent(id INTEGER PRIMARY KEY); INSERT INTO parent VALUES(1);"
	for name, script := range map[string]string{
		"nothing to restore": kept,
		"orphaned rows":      kept + "CREATE TABLE child(p INTEGER REFERENCES parent(id)); UPDATE parent SET id=2; INSERT INTO child VALUES(2);",
	} {
		e, root, exec := databaseFixture(t)
		_, err := exec(e.sessionID, script, false)
		testutil.FailErr(t, "seed", err)
		var databases wire.SessionDatabases
		operations := databaseOperations(t)
		listed := sendDatabaseRequest(t, t.Context(), e, operations["listSessionDatabases"], databaseRequest{})
		testutil.FailErr(t, "decode", json.Unmarshal(listed.Body.Bytes(), &databases))
		request := wire.DatabaseArchiveRequest{Action: "restore", Mode: "inspect", RootID: root, Generation: databases.Entries[0].Generation, OperationID: uuid.NewString()}
		got := sendDatabaseRequest(t, t.Context(), e, operations["reviewSessionDatabaseArchive"], databaseRequest{body: request})
		if got.Code == http.StatusOK {
			var reviewed wire.DatabaseArchiveResult
			testutil.FailErr(t, "decode", json.Unmarshal(got.Body.Bytes(), &reviewed))
			request.Mode, request.Digest = "apply", reviewed.Digest
			got = sendDatabaseRequest(t, t.Context(), e, operations["reviewSessionDatabaseArchive"], databaseRequest{body: request})
		}
		if got.Code < http.StatusBadRequest || got.Code >= http.StatusInternalServerError {
			t.Errorf("%s: %d %s", name, got.Code, got.Body.String())
		}
	}
}

// cutContext is canceled at the given check of its state.
type cutContext struct {
	context.Context
	cancel context.CancelFunc
	left   *atomic.Int64
}

func (c cutContext) Err() error {
	if c.left.Add(-1) < 0 {
		c.cancel()
	}
	return c.Context.Err()
}

// A request may be interrupted at any point. Once its change is saved, the
// answer is a success or says that the change may be saved.
func TestDatabaseAnswerNeverDeniesASavedChange(t *testing.T) {
	e, root, exec := databaseFixture(t)
	operations := databaseOperations(t)
	generation := func() int64 {
		t.Helper()
		var databases wire.SessionDatabases
		got := sendDatabaseRequest(t, t.Context(), e, operations["listSessionDatabases"], databaseRequest{})
		testutil.FailErr(t, "decode", json.Unmarshal(got.Body.Bytes(), &databases))
		if len(databases.Entries) != 1 {
			t.Fatalf("list %s", got.Body.String())
		}
		return databases.Entries[0].Generation
	}
	// restore approves a restore that is cut at one check, and returns how
	// many checks were left.
	restore := func(cut int64) int64 {
		t.Helper()
		_, err := exec(e.sessionID, "UPDATE tasks SET i=i+1", false)
		testutil.FailErr(t, "change", err)
		before := generation()
		request := wire.DatabaseArchiveRequest{Action: "restore", Mode: "inspect", RootID: root, Generation: before, OperationID: uuid.NewString()}
		reviewed := sendDatabaseRequest(t, t.Context(), e, operations["reviewSessionDatabaseArchive"], databaseRequest{body: request})
		var review wire.DatabaseArchiveResult
		testutil.FailErr(t, "decode", json.Unmarshal(reviewed.Body.Bytes(), &review))
		if reviewed.Code != http.StatusOK {
			t.Fatalf("review %d %s", reviewed.Code, reviewed.Body.String())
		}
		request.Mode, request.Digest = "apply", review.Digest
		parent, cancel := context.WithCancel(t.Context())
		defer cancel()
		ctx := cutContext{parent, cancel, new(atomic.Int64)}
		ctx.left.Store(cut)
		got := sendDatabaseRequest(t, ctx, e, operations["reviewSessionDatabaseArchive"], databaseRequest{body: request})
		var failure wire.ErrorResponse
		if got.Code != http.StatusOK && got.Body.Len() > 0 {
			testutil.FailErr(t, "decode", json.Unmarshal(got.Body.Bytes(), &failure))
		}
		if generation() != before && got.Code != http.StatusOK && failure.Code != wire.ApiErrorCodeDatabaseCommitUnconfirmed {
			t.Errorf("cut at check %d: the restore was saved, and the answer is %d %s", cut, got.Code, got.Body.String())
		}
		return ctx.left.Load()
	}
	const plenty = 1 << 40
	checks := plenty - restore(plenty)
	if checks <= 0 {
		t.Fatal("the request never checks its context")
	}
	for cut := checks; cut >= 0; {
		restore(cut)
		if checks-cut < 40 {
			cut--
			continue
		}
		cut -= max(1, checks/40)
	}
}
