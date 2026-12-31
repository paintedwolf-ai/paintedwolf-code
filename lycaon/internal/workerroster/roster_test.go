package workerroster_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

type jobs map[string]*api.WorkerTask

func (j jobs) Get(id string) (*api.WorkerTask, bool) { t, ok := j[id]; return t, ok }
func (j jobs) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	task, ok := j.Get(id)
	return task, ok, nil
}

type decisions map[string]api.WorkerDecisionRequest

func (d decisions) Get(_ context.Context, child string) (api.WorkerDecisionRequest, bool, error) {
	r, ok := d[child]
	return r, ok, nil
}

type touches map[string][]string

func (t touches) Paths(jobID string) []string { return t[jobID] }

type fixture struct {
	db      *db.Store
	records *workerrecords.Store
	jobs    jobs
	dec     decisions
	touches touches
	coord   workerrecords.Actor
	source  workerroster.Source
}

func now() string { return timelayout.Format(time.Now().UTC()) }

func newFixture(t *testing.T) *fixture {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "roster.db")
	testdbseed.InsertSession(t, sqlDB, "coord", testdbseed.DefaultProjectID)
	f := &fixture{db: sqlDB, records: workerrecords.New(sqlDB), jobs: jobs{}, dec: decisions{}, touches: touches{},
		coord: workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}}
	f.source = workerroster.Source{Reader: workerops.Reader{Records: f.records, Jobs: f.jobs, Decisions: f.dec}, Touches: f.touches, Shown: workerroster.NewShownQuestions()}
	return f
}

// worker creates a worker with its own child session.
func (f *fixture) worker(t *testing.T, name, agent string) string {
	t.Helper()
	child := "child-" + name
	_, err := f.db.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', ?, ?, ?, ?, 'coord', NULL)`, child, testdbseed.DefaultProjectID, agent, now(), now(), now())
	testutil.FailErr(t, "insert child", err)
	w, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-" + name}, workerrecords.WorkerSpec{
		Name: name, AgentType: agent, ScopeMode: "write", Charter: api.WorkerTaskCharter{Goal: "brief of " + name}, ChildSessionID: child,
	})
	testutil.FailErr(t, "create worker", err)
	return w.WorkerID
}

func (f *fixture) workerScope(t *testing.T, workerID string) *api.TaskScope {
	t.Helper()
	var mode string
	testutil.FailErr(t, "read worker scope_mode", f.db.QueryRowContext(t.Context(), `SELECT scope_mode FROM workers WHERE id = ?`, workerID).Scan(&mode))
	if mode == workerrecords.ScopeWrite {
		return &api.TaskScope{Mode: api.TaskScopeModeWrite}
	}
	return &api.TaskScope{Mode: api.TaskScopeModeRead}
}

func (f *fixture) admit(t *testing.T, workerID, jobID string, status api.WorkerStatus) {
	t.Helper()
	_, err := f.db.ExecContext(t.Context(), `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES (?, ?, 'coord', (SELECT child_session_id FROM workers WHERE id = ?), 'implementer', ?, 'p', 'b', ?)`, jobID, testdbseed.DefaultProjectID, workerID, string(status), now())
	testutil.FailErr(t, "insert job", err)
	scope := f.workerScope(t, workerID)
	task := &api.WorkerTask{ID: jobID, ParentSessionID: "coord", Status: status, Scope: scope}
	task.WorkspaceKind = workerrecords.JobWorkPlace(workerrecords.JobWorkPlaceInput{Task: task}).Kind
	f.jobs[jobID] = task
	_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-" + jobID}, workerID, workerrecords.RoundSpec{JobID: jobID, ExecutionTarget: "local"})
	testutil.FailErr(t, "admit", err)
}

func (f *fixture) settle(t *testing.T, workerID, jobID, checkpoint string, changed []string) {
	t.Helper()
	_, err := f.db.ExecContext(t.Context(), `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', ?)`, "result-"+jobID, jobID, now())
	testutil.FailErr(t, "insert result", err)
	n, err := db.New(f.db).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{SettledAt: db.NullString(timelayout.Format(time.Now().UTC())), CheckpointID: checkpoint, JobID: jobID})
	if err == nil && n != 1 {
		t.Fatalf("settle %s touched %d rounds", jobID, n)
	}
	testutil.FailErr(t, "settle", err)
	var summary *api.ChangedPathSummary
	if len(changed) > 0 {
		entries := make([]workercompletion.ChangedEntry, 0, len(changed))
		for _, p := range changed {
			entries = append(entries, workercompletion.ChangedEntry{Path: p, Kind: workercompletion.ChangedEntryKindFile})
		}
		s, err := workercompletion.SummarizeChangedEntries(entries, nil)
		testutil.FailErr(t, "summarize", err)
		summary = &s
	}
	scope := f.workerScope(t, workerID)
	task := &api.WorkerTask{ID: jobID, ParentSessionID: "coord", Status: api.WorkerStatusComplete, Scope: scope, Result: &api.WorkerResult{
		CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"},
		ChangeReport:     &api.WorkerChangeReport{ChangedPaths: changed, Changed: summary},
	}}
	task.WorkspaceKind = workerrecords.JobWorkPlace(workerrecords.JobWorkPlaceInput{Task: task}).Kind
	f.jobs[jobID] = task
}

func rowByName(t *testing.T, r workerroster.Roster, name string) workerroster.Row {
	t.Helper()
	for _, row := range r.Rows {
		if row.Name == name {
			return row
		}
	}
	t.Fatalf("roster has no %s: %+v", name, r.Rows)
	return workerroster.Row{}
}

// Each row carries the derived state, the result handle and disposition, the
// pending question, and the paths read and changed across the worker's rounds.
func TestRosterRowsCarryStateResultQuestionAndPaths(t *testing.T) {
	f := newFixture(t)
	builder := f.worker(t, "builder", "implementer")
	f.admit(t, builder, "job-b1", api.WorkerStatusRunning)
	f.touches["job-b1"] = []string{"src/a.go", "src/b.go"}
	f.settle(t, builder, "job-b1", "checkpoint-b1", []string{"src/a.go"})

	asker := f.worker(t, "asker", "implementer")
	f.admit(t, asker, "job-a1", api.WorkerStatusRunning)
	f.dec["child-asker"] = api.WorkerDecisionRequest{WorkerID: "job-a1", Question: "Which parser?"}

	roster, err := f.source.Build(t.Context(), "coord")
	testutil.FailErr(t, "build roster", err)

	b := rowByName(t, roster, "builder")
	if b.State != api.WorkerStateDelivered || b.Result == nil || b.Result.Handle != "result-job-b1" || b.Result.Disposition != "open" {
		t.Fatalf("builder row = %+v", b)
	}
	if !slices.Equal(b.Changed.Shown, []string{"src/a.go"}) || !slices.Equal(b.Read.Shown, []string{"src/a.go", "src/b.go"}) {
		t.Fatalf("builder paths = read %v changed %v", b.Read, b.Changed)
	}
	if b.About != "brief of builder" {
		t.Fatalf("builder about = %q", b.About)
	}
	a := rowByName(t, roster, "asker")
	if a.State != api.WorkerStateAsking || a.Question != "Which parser?" {
		t.Fatalf("asker row = %+v", a)
	}
	if roster.Rows[0].Name != "asker" {
		t.Fatalf("an asking worker comes first: %+v", roster.Rows)
	}
}

// A shelved result shows its disposition; closed workers are left out.
func TestRosterShowsDispositionsAndLeavesOutClosedWorkers(t *testing.T) {
	f := newFixture(t)
	keeper := f.worker(t, "keeper", "implementer")
	f.admit(t, keeper, "job-k1", api.WorkerStatusRunning)
	f.settle(t, keeper, "job-k1", "checkpoint-k1", nil)
	_, err := f.records.SetChange(t.Context(), f.coord, workerrecords.Op{ID: "shelve"}, "result-job-k1", workerrecords.Change{State: workerrecords.ChangeShelved, ShelveReason: "later"})
	testutil.FailErr(t, "shelve", err)
	gone := f.worker(t, "gone", "implementer")
	_, err = f.records.Close(t.Context(), f.coord, workerrecords.Op{ID: "close"}, gone, "withdrawn")
	testutil.FailErr(t, "close", err)

	roster, err := f.source.Build(t.Context(), "coord")
	testutil.FailErr(t, "build roster", err)
	if k := rowByName(t, roster, "keeper"); k.Result == nil || k.Result.Disposition != workerrecords.ChangeShelved {
		t.Fatalf("keeper row = %+v", k)
	}
	for _, row := range roster.Rows {
		if row.Name == "gone" {
			t.Fatalf("closed worker listed: %+v", roster.Rows)
		}
	}
}

// The roster keeps MaxRows rows, counts the rest, and bounds each path list.
func TestRosterIsBounded(t *testing.T) {
	f := newFixture(t)
	var first string
	for i := range workerroster.MaxRows + 3 {
		id := f.worker(t, fmt.Sprintf("w%02d", i), "implementer")
		if first == "" {
			first = id
		}
	}
	f.admit(t, first, "job-many", api.WorkerStatusRunning)
	for i := range workerroster.MaxPaths + 4 {
		f.touches["job-many"] = append(f.touches["job-many"], fmt.Sprintf("p%02d", i))
	}
	roster, err := f.source.Build(t.Context(), "coord")
	testutil.FailErr(t, "build roster", err)
	if len(roster.Rows) != workerroster.MaxRows || roster.Omitted != 3 {
		t.Fatalf("rows=%d omitted=%d", len(roster.Rows), roster.Omitted)
	}
	w := rowByName(t, roster, "w00")
	if len(w.Read.Shown) != workerroster.MaxPaths || w.Read.Omitted != 4 {
		t.Fatalf("read paths = %+v", w.Read)
	}
}

// A settled round's notice names its worker, result handle, report status,
// and changed paths.
func TestResultNoticeDescribesTheSettledRound(t *testing.T) {
	f := newFixture(t)
	fixer := f.worker(t, "fixer", "implementer")
	f.admit(t, fixer, "job-f1", api.WorkerStatusRunning)
	f.settle(t, fixer, "job-f1", "checkpoint-f1", []string{"src/enc.go"})

	notice, _, err := f.source.ResultNotice(t.Context(), "job-f1")
	testutil.FailErr(t, "result notice", err)
	if notice == nil || notice.Worker != "fixer" || notice.ResultHandle != "result-job-f1" || notice.LegStatus != "complete" {
		t.Fatalf("notice = %+v", notice)
	}
	if !slices.Equal(notice.Changed, []string{"src/enc.go"}) {
		t.Fatalf("notice paths = %+v", notice)
	}
	if got, _, err := f.source.ResultNotice(t.Context(), "job-unknown"); got != nil || err != nil {
		t.Fatalf("job without a round: notice=%v err=%v", got, err)
	}
}

// The board lists every open worker, beyond the request's row bound, with the
// same state, result and paths the roster carries.
func TestBoardListsEveryOpenWorker(t *testing.T) {
	f := newFixture(t)
	builder := f.worker(t, "builder", "implementer")
	f.admit(t, builder, "job-b1", api.WorkerStatusRunning)
	f.settle(t, builder, "job-b1", "checkpoint-b1", []string{"src/a.go"})
	for i := range workerroster.MaxRows {
		f.worker(t, fmt.Sprintf("idle%02d", i), "implementer")
	}
	rows, err := f.source.Board(t.Context(), "coord")
	testutil.FailErr(t, "board", err)
	if len(rows) != workerroster.MaxRows+1 {
		t.Fatalf("board rows = %d want %d", len(rows), workerroster.MaxRows+1)
	}
	b := rows[0]
	if b.Name != "builder" || b.State != api.WorkerStateDelivered || b.ResultHandle != "result-job-b1" ||
		b.ResultDisposition != api.WorkerResultOpen || !slices.Equal(b.ChangedPaths, []string{"src/a.go"}) {
		t.Fatalf("builder board row = %+v", b)
	}
}

// Board projects the paused (parked) state reason onto the wire enum alongside
// a distinct reason control, agreeing with the domain derivation.
func TestBoardProjectsParkedAndDistinctWireReasons(t *testing.T) {
	f := newFixture(t)
	parked := f.worker(t, "parked", "implementer")
	f.admit(t, parked, "job-parked", api.WorkerStatusWaiting)
	f.jobs["job-parked"].ParkedReason = "waiting for build"

	queued := f.worker(t, "queued", "implementer")
	f.admit(t, queued, "job-queued", api.WorkerStatusPending)

	rows, err := f.source.Board(t.Context(), "coord")
	testutil.FailErr(t, "board", err)
	byName := map[string]api.BoardWorker{}
	for _, row := range rows {
		byName[row.Name] = row
	}

	p, ok := byName["parked"]
	if !ok {
		t.Fatalf("missing parked board row: %+v", rows)
	}
	if p.State != api.WorkerStateWorking || p.Reason != api.WorkerStateReasonParked ||
		string(p.Reason) != string(workerstate.ReasonParked) || p.ParkedReason != "waiting for build" {
		t.Fatalf("parked board row = %+v, want state=%q reason=%q parked_reason=%q",
			p, api.WorkerStateWorking, api.WorkerStateReasonParked, "waiting for build")
	}

	q, ok := byName["queued"]
	if !ok {
		t.Fatalf("missing queued board row: %+v", rows)
	}
	if q.State != api.WorkerStateWorking || q.Reason != api.WorkerStateReasonQueued ||
		string(q.Reason) != string(workerstate.ReasonQueued) {
		t.Fatalf("queued board row = %+v, want state=%q reason=%q",
			q, api.WorkerStateWorking, api.WorkerStateReasonQueued)
	}
	if p.Reason == q.Reason {
		t.Fatalf("control reason must be distinct from parked reason: both %q", p.Reason)
	}
}

// A question counts as shown once a request frame renders it, and only that
// question; it can be taken once.
func TestShownQuestionsFollowTheRenderedFrame(t *testing.T) {
	f := newFixture(t)
	asker := f.worker(t, "asker", "implementer")
	f.admit(t, asker, "job-a1", api.WorkerStatusRunning)
	question := api.WorkerDecisionRequest{WorkerID: "job-a1", Question: "Which parser?"}
	if f.source.Shown.Take("coord", "job-a1", question) {
		t.Fatal("a question was taken before any frame showed it")
	}
	f.dec["child-asker"] = question
	_, _, err := f.source.Template(t.Context(), "coord")
	testutil.FailErr(t, "render frame", err)
	changed := question
	changed.Question = "Which lexer?"
	if f.source.Shown.Take("coord", "job-a1", changed) {
		t.Fatal("a different question was taken")
	}
	if !f.source.Shown.Take("coord", "job-a1", question) {
		t.Fatal("the shown question was not taken")
	}
	if f.source.Shown.Take("coord", "job-a1", question) {
		t.Fatal("the question was taken twice")
	}
}

func TestRosterScaleRecencyWorkspaceStatesLabelsAndRoundPathScanBound(t *testing.T) {
	f := newFixture(t)
	// Seed read-scope, preparing, refreshed, reset, and long-history workers.
	_, err := f.db.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('child-reader', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'repo-researcher', ?, ?, ?, 'coord', NULL)`, testdbseed.DefaultProjectID, now(), now(), now())
	testutil.FailErr(t, "insert reader child", err)
	readerW, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-reader"}, workerrecords.WorkerSpec{
		Name: "reader", AgentType: "repo-researcher", ScopeMode: "read", Charter: api.WorkerTaskCharter{Goal: "read repo"}, ChildSessionID: "child-reader",
	})
	testutil.FailErr(t, "create reader", err)
	f.admit(t, readerW.WorkerID, "job-reader-1", api.WorkerStatusRunning)

	prepW := f.worker(t, "prep-writer", "implementer")
	_ = prepW

	refreshedW := f.worker(t, "refreshed-writer", "implementer")
	f.admit(t, refreshedW, "job-ref-1", api.WorkerStatusRunning)
	f.settle(t, refreshedW, "job-ref-1", "cp-ref-1", []string{"pkg/ref.go"})
	_, err = f.db.ExecContext(t.Context(), `INSERT INTO landed_changes (id, worker_job_id, canonical_path, created_at) VALUES ('landed-ref-1', 'job-ref-1', '/repo', ?)`, now())
	testutil.FailErr(t, "insert landed ref", err)
	_, err = f.records.SetChange(t.Context(), f.coord, workerrecords.Op{ID: "land-ref"}, "result-job-ref-1", workerrecords.Change{State: workerrecords.ChangeLanded, LandedChangeID: "landed-ref-1"})
	testutil.FailErr(t, "land ref", err)
	_, err = f.records.RecordPreparation(t.Context(), f.coord, workerrecords.Op{ID: "prep-ref"}, refreshedW, workerrecords.Preparation{
		PreparationRef: "/lanes/ref", SourceResultID: "result-job-ref-1", BindingGeneration: 2,
	})
	testutil.FailErr(t, "record prep ref", err)

	resetW := f.worker(t, "reset-writer", "implementer")
	f.admit(t, resetW, "job-rst-1", api.WorkerStatusRunning)
	f.settle(t, resetW, "job-rst-1", "cp-rst-1", []string{"pkg/rst.go"})
	_, err = f.records.SetChange(t.Context(), f.coord, workerrecords.Op{ID: "rej-rst"}, "result-job-rst-1", workerrecords.Change{State: workerrecords.ChangeRejected})
	testutil.FailErr(t, "reject rst", err)

	// Long-history worker with 45 rounds; round 1 path is outside MaxRoundPathScan (32).
	longW := f.worker(t, "long-history", "implementer")
	for i := 1; i <= 45; i++ {
		jobID := fmt.Sprintf("job-lh-%02d", i)
		if i == 1 {
			f.admit(t, longW, jobID, api.WorkerStatusRunning)
			f.touches[jobID] = []string{"ancient/round1.go"}
		} else {
			_, jErr := f.db.ExecContext(t.Context(), `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
				VALUES (?, ?, 'coord', 'child-long-history', 'implementer', 'running', 'p', 'b', ?)`, jobID, testdbseed.DefaultProjectID, now())
			testutil.FailErr(t, "insert lh job", jErr)
			f.jobs[jobID] = &api.WorkerTask{ID: jobID, ParentSessionID: "coord", Status: api.WorkerStatusRunning, WorkspaceKind: api.WorkerWorkspaceKindOwnFolder}
			_, sErr := f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: fmt.Sprintf("start-lh-%02d", i)}, longW, workerrecords.RoundSpec{
				JobID: jobID, StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local", Instruction: fmt.Sprintf("lh %d", i),
			})
			testutil.FailErr(t, "start lh round", sErr)
			if i == 45 {
				f.touches[jobID] = []string{"recent/round45.go"}
			}
		}
		f.settle(t, longW, jobID, "", nil)
		if i < 45 {
			_, _ = f.records.AccountResult(t.Context(), f.coord, workerrecords.Op{ID: fmt.Sprintf("acct-lh-%02d", i)}, "result-"+jobID)
		}
	}

	// Add 45 idle workers with distinct updated_at timestamps to verify recency ordering within equal priority.
	for i := range 45 {
		name := fmt.Sprintf("idle-%02d", i)
		id := f.worker(t, name, "implementer")
		_, err := f.records.RecordPreparation(t.Context(), f.coord, workerrecords.Op{ID: "prep-" + name}, id, workerrecords.Preparation{
			PreparationRef: "/lanes/" + name, BindingGeneration: 1,
		})
		testutil.FailErr(t, "prep idle", err)
		ts := fmt.Sprintf("2026-11-15T12:%02d:00Z", i)
		_, err = f.db.ExecContext(t.Context(), `UPDATE workers SET updated_at = ? WHERE id = ?`, ts, id)
		testutil.FailErr(t, "stamp updated_at", err)
	}

	boardRows, err := f.source.Board(t.Context(), "coord")
	testutil.FailErr(t, "board 50 workers", err)
	if len(boardRows) != 50 {
		t.Fatalf("board rows = %d, want 50", len(boardRows))
	}

	byName := map[string]api.BoardWorker{}
	var idleOrder []string
	for _, r := range boardRows {
		byName[r.Name] = r
		if len(r.Name) > 5 && r.Name[:5] == "idle-" {
			idleOrder = append(idleOrder, r.Name)
		}
	}
	if idleOrder[0] != "idle-44" || idleOrder[len(idleOrder)-1] != "idle-00" {
		t.Fatalf("idle recency order = first:%s last:%s", idleOrder[0], idleOrder[len(idleOrder)-1])
	}
	if byName["reader"].WorkspaceState != "shared" || byName["reader"].WorkspaceLabel != "shared read view" {
		t.Fatalf("reader workspace = %+v", byName["reader"])
	}
	if byName["prep-writer"].WorkspaceState != "preparing" || byName["prep-writer"].WorkspaceLabel != "preparing workspace" {
		t.Fatalf("prep-writer workspace = %+v", byName["prep-writer"])
	}
	if byName["refreshed-writer"].WorkspaceState != "refreshed" || byName["refreshed-writer"].DispositionLabel != "changes landed" {
		t.Fatalf("refreshed-writer = %+v", byName["refreshed-writer"])
	}
	if byName["reset-writer"].WorkspaceState != "reset" || byName["reset-writer"].DispositionLabel != "changes rejected" {
		t.Fatalf("reset-writer = %+v", byName["reset-writer"])
	}
	lh := byName["long-history"]
	if slices.Contains(lh.ReadPaths, "ancient/round1.go") || !slices.Contains(lh.ReadPaths, "recent/round45.go") {
		t.Fatalf("long-history read paths = %v, want recent window only", lh.ReadPaths)
	}

	tmplRows, omitted, err := f.source.Template(t.Context(), "coord")
	testutil.FailErr(t, "template", err)
	if len(tmplRows) != workerroster.MaxRows || omitted != 50-workerroster.MaxRows {
		t.Fatalf("template rows=%d omitted=%d", len(tmplRows), omitted)
	}
	var tasks []api.WorkerTask
	for _, job := range f.jobs {
		tasks = append(tasks, *job)
	}
	plan, err := f.source.MergePlan(t.Context(), "coord", tasks)
	testutil.FailErr(t, "open results", err)
	for _, e := range plan.Entries {
		if e.Worker == "long-history" {
			t.Fatalf("no-change history appeared as pending: %+v", e)
		}
	}
}

// Closing a worker decides nothing about its changes. Setting them aside or rejecting them does.
func TestOpenResultsKeepEveryUndecidedChange(t *testing.T) {
	for name, tc := range map[string]struct {
		change string
		closed bool
		listed bool
	}{
		"open":             {listed: true},
		"shelved":          {change: workerrecords.ChangeShelved},
		"closed":           {closed: true, listed: true},
		"shelved, closed":  {change: workerrecords.ChangeShelved, closed: true},
		"rejected":         {change: workerrecords.ChangeRejected},
		"rejected, closed": {change: workerrecords.ChangeRejected, closed: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			workerID := f.worker(t, "writer", "implementer")
			f.admit(t, workerID, "job", api.WorkerStatusRunning)
			f.settle(t, workerID, "job", "checkpoint", []string{"a.go"})
			if tc.change != "" {
				change := workerrecords.Change{State: tc.change}
				if tc.change == workerrecords.ChangeShelved {
					change.ShelveReason = "later"
				}
				_, err := f.records.SetChange(t.Context(), f.coord, workerrecords.Op{ID: "change"}, "result-job", change)
				testutil.FailErr(t, "set change", err)
			}
			if tc.closed {
				_, err := f.records.Close(t.Context(), f.coord, workerrecords.Op{ID: "close"}, workerID, workerrecords.CloseWithdrawn)
				testutil.FailErr(t, "close", err)
			}
			results, err := f.source.LatestResults(t.Context(), "coord", []api.WorkerTask{*f.jobs["job"]}, "")
			testutil.FailErr(t, "open results", err)
			if listed := len(results) == 1 && results[0].Handle == "result-job"; listed != tc.listed || len(results) > 1 {
				t.Fatalf("open results = %+v, want listed %t", results, tc.listed)
			}
		})
	}
}

// A worker shows that its saved changes are damaged while its result waits for a decision, and no
// longer once a new round replaces it or the result is decided.
func TestADamagedResultShowsOnItsWorkerUntilItIsReplacedOrDecided(t *testing.T) {
	for name, tc := range map[string]struct {
		then func(t *testing.T, f *fixture, workerID string)
		want api.WorkerRosterWorkspaceState
	}{
		"waiting": {func(*testing.T, *fixture, string) {}, api.WorkerRosterWorkspaceStateUnreadable},
		"shelved": {func(t *testing.T, f *fixture, _ string) {
			_, err := f.records.SetChange(t.Context(), f.coord, workerrecords.Op{ID: "shelve"}, "result-job-1", workerrecords.Change{State: workerrecords.ChangeShelved, ShelveReason: "later"})
			testutil.FailErr(t, "shelve", err)
		}, api.WorkerRosterWorkspaceStateUnreadable},
		"working again": {func(t *testing.T, f *fixture, workerID string) {
			_, err := f.db.ExecContext(t.Context(), `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
				VALUES ('job-2', ?, 'coord', 'child-writer', 'implementer', 'running', 'p', 'b', ?)`, testdbseed.DefaultProjectID, now())
			testutil.FailErr(t, "insert job", err)
			f.jobs["job-2"] = &api.WorkerTask{ID: "job-2", ParentSessionID: "coord", Status: api.WorkerStatusRunning, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}, WorkspaceKind: api.WorkerWorkspaceKindOwnFolder}
			_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "start-2"}, workerID, workerrecords.RoundSpec{JobID: "job-2", ExecutionTarget: "local", Instruction: "again"})
			testutil.FailErr(t, "start round", err)
		}, api.WorkerRosterWorkspaceStateRetained},
		"rejected": {func(t *testing.T, f *fixture, _ string) {
			_, err := f.records.SetChange(t.Context(), f.coord, workerrecords.Op{ID: "reject"}, "result-job-1", workerrecords.Change{State: workerrecords.ChangeRejected})
			testutil.FailErr(t, "reject", err)
		}, api.WorkerRosterWorkspaceStateReset},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.source.ResultUnreadable = func(jobID string) bool { return jobID == "job-1" }
			workerID := f.worker(t, "writer", "implementer")
			f.admit(t, workerID, "job-1", api.WorkerStatusRunning)
			f.settle(t, workerID, "job-1", "cp-1", []string{"pkg/a.go"})
			tc.then(t, f, workerID)
			board, err := f.source.Board(t.Context(), "coord")
			testutil.FailErr(t, "board", err)
			if len(board) != 1 || board[0].WorkspaceState != tc.want {
				t.Fatalf("board = %+v, want workspace %s", board, tc.want)
			}
		})
	}
}

func TestRosterWorkspaceStateDistinguishesReadOnlyIsolatedAndUnreadable(t *testing.T) {
	cases := []struct {
		name string
		job  *api.WorkerTask
		want api.WorkerRosterWorkspaceState
	}{
		{
			name: "ordinary read-only job is shared",
			job: &api.WorkerTask{
				ID: "job-ro", ParentSessionID: "coord", Status: api.WorkerStatusRunning,
				Scope:         &api.TaskScope{Mode: api.TaskScopeModeRead},
				WorkspaceKind: api.WorkerWorkspaceKindProject,
			},
			want: api.WorkerRosterWorkspaceStateShared,
		},
		{
			name: "isolated read-only job has its own folder",
			job: &api.WorkerTask{
				ID: "job-ro", ParentSessionID: "coord", Status: api.WorkerStatusRunning,
				Scope:         &api.TaskScope{Mode: api.TaskScopeModeRead},
				WorkerFolders: api.WorkerFolders{IsolatedWorkspace: true},
				WorkspaceKind: api.WorkerWorkspaceKindOwnFolder,
			},
			want: api.WorkerRosterWorkspaceStateRetained,
		},
		{
			name: "isolated read-only job while preparing reports preparing",
			job: &api.WorkerTask{
				ID: "job-ro", ParentSessionID: "coord", Status: api.WorkerStatusRunning,
				Scope:                &api.TaskScope{Mode: api.TaskScopeModeRead},
				WorkerFolders:        api.WorkerFolders{IsolatedWorkspace: true},
				WorkspaceKind:        api.WorkerWorkspaceKindOwnFolder,
				WorkspacePreparation: &api.WorkspacePreparation{Stage: "copying"},
			},
			want: api.WorkerRosterWorkspaceStatePreparing,
		},
		{
			name: "empty workspace kind is treated as unreadable",
			job: &api.WorkerTask{
				ID: "job-ro", ParentSessionID: "coord", Status: api.WorkerStatusRunning,
				Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
			},
			want: api.WorkerRosterWorkspaceStateUnreadable,
		},
		{
			name: "unreadable job is never reported as shared",
			job: &api.WorkerTask{
				ID: "job-ro", ParentSessionID: "coord", Status: api.WorkerStatusRunning,
				Scope:         &api.TaskScope{Mode: api.TaskScopeModeRead},
				WorkspaceKind: api.WorkerWorkspaceKindUnreadable,
			},
			want: api.WorkerRosterWorkspaceStateUnreadable,
		},
		{
			name: "missing stored job is unreadable",
			job:  nil,
			want: api.WorkerRosterWorkspaceStateUnreadable,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			child := "child-reader"
			_, err := f.db.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
				VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'explorer', ?, ?, ?, 'coord', NULL)`, child, testdbseed.DefaultProjectID, now(), now(), now())
			testutil.FailErr(t, "insert child", err)
			w, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-reader"}, workerrecords.WorkerSpec{
				Name: "reader", AgentType: "explorer", ScopeMode: workerrecords.ScopeRead, Charter: api.WorkerTaskCharter{Goal: "read repo"}, ChildSessionID: child,
			})
			testutil.FailErr(t, "create reader worker", err)
			_, err = f.db.ExecContext(t.Context(), `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
				VALUES ('job-ro', ?, 'coord', ?, 'explorer', 'running', 'p', 'b', ?)`, testdbseed.DefaultProjectID, child, now())
			testutil.FailErr(t, "insert job", err)
			if tc.job != nil {
				f.jobs["job-ro"] = tc.job
			}
			_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-job-ro"}, w.WorkerID, workerrecords.RoundSpec{JobID: "job-ro", ExecutionTarget: "local"})
			testutil.FailErr(t, "admit round", err)

			board, err := f.source.Board(t.Context(), "coord")
			testutil.FailErr(t, "board", err)
			if len(board) != 1 || board[0].WorkspaceState != tc.want {
				t.Fatalf("board = %+v, want workspace state %s", board, tc.want)
			}
		})
	}
}

func TestDamagedWorkerAndPeerShareBoard(t *testing.T) {
	f := newFixture(t)
	workerID := f.worker(t, "surveyor", "implementer")
	peer := f.worker(t, "other", "implementer")
	f.admit(t, workerID, "active", api.WorkerStatusRunning)
	_, err := f.db.ExecContext(t.Context(), "UPDATE workers SET files_json='[null]' WHERE id=?", workerID)
	testutil.FailErr(t, "damage file list", err)
	rows, err := f.source.Board(t.Context(), "coord")
	testutil.FailErr(t, "read board", err)
	states := make(map[string]api.BoardWorker)
	for _, row := range rows {
		states[row.WorkerID] = row
	}
	damaged := states[workerID]
	if damaged.State != api.WorkerStateWorking || damaged.Reason != api.WorkerStateReasonInstructionsUnreadable || damaged.LatestJobID != "active" || states[peer].State != api.WorkerStateIdle {
		t.Fatalf("board = %+v", rows)
	}
}

// damagedJobs answers for the listed jobs as the store does for a stored value it cannot use.
type damagedJobs struct {
	jobs
	damaged map[string]bool
}

func (j damagedJobs) ReadTask(ctx context.Context, id string) (*api.WorkerTask, bool, error) {
	task, found, err := j.jobs.ReadTask(ctx, id)
	if !j.damaged[id] {
		return task, found, err
	}
	readable := *task
	readable.WorkspaceKind = api.WorkerWorkspaceKindUnreadable
	return nil, false, &jobstate.DamagedError{Task: &readable, Err: errors.New("unknown merge status")}
}

// A damaged job says so on its own worker, and leaves every other worker listed and usable.
func TestADamagedJobLeavesOtherWorkersListed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		settled bool
		earlier bool
		want    workerstate.View
	}{
		{name: "running", want: workerstate.View{State: api.WorkerStateWorking, Reason: workerstate.ReasonUnreadable}},
		{name: "settled", settled: true, want: workerstate.View{State: api.WorkerStateRecovering, Reason: workerstate.ReasonUnreadable}},
		{name: "earlier round", settled: true, earlier: true, want: workerstate.View{State: api.WorkerStateWorking}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			for _, name := range []string{"first", "second", "third"} {
				id, job := f.worker(t, name, "implementer"), "job-"+name
				f.admit(t, id, job, api.WorkerStatusRunning)
				if name != "second" || tc.settled {
					f.settle(t, id, job, "checkpoint-"+name, []string{name + ".go"})
				}
				if name == "second" && tc.earlier {
					f.admit(t, id, "job-second-next", api.WorkerStatusRunning)
				}
			}
			f.source.Reader.Jobs = damagedJobs{jobs: f.jobs, damaged: map[string]bool{"job-second": true}}

			roster, err := f.source.Build(t.Context(), "coord")
			testutil.FailErr(t, "build roster", err)
			if got := rowByName(t, roster, "second"); got.State != tc.want.State || got.Reason != tc.want.Reason {
				t.Errorf("damaged worker = %s (%s), want %s (%s)", got.State, got.Reason, tc.want.State, tc.want.Reason)
			}
			for _, name := range []string{"first", "third"} {
				if got := rowByName(t, roster, name); got.State != api.WorkerStateDelivered || !slices.Equal(got.Changed.Shown, []string{name + ".go"}) || len(got.ResultOps) == 0 {
					t.Errorf("worker beside a damaged one = %+v", got)
				}
			}
			board, err := f.source.Board(t.Context(), "coord")
			testutil.FailErr(t, "read board", err)
			if len(board) != 3 {
				t.Errorf("board lists %d workers, want 3", len(board))
			}
			tools, err := f.source.Reader.SessionAffordances(t.Context(), f.coord, workerops.AffordanceScope{})
			testutil.FailErr(t, "read the coordinator's worker tools", err)
			if !tools.InstructWorker || !tools.WorkerCancel || len(tools.ObservedRounds) != 3 {
				t.Errorf("worker tools = %+v", tools)
			}
		})
	}
}

func TestWorkspaceRecoveryIsIndependentOfInstructions(t *testing.T) {
	for _, tc := range []struct {
		name, scope                string
		started, damaged, recovery bool
		want                       api.WorkerRosterWorkspaceState
	}{
		{"read", "read", true, true, false, api.WorkerRosterWorkspaceStateShared},
		{"planned", "write", false, true, false, api.WorkerRosterWorkspaceStatePreparing},
		{"retained", "write", true, true, false, api.WorkerRosterWorkspaceStateRetained},
		{"both", "write", true, true, true, api.WorkerRosterWorkspaceStateRecovering},
		{"workspace", "write", true, false, true, api.WorkerRosterWorkspaceStateRecovering},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			id := f.worker(t, "reader", "implementer")
			_, err := f.db.ExecContext(t.Context(), "UPDATE workers SET scope_mode=? WHERE id=?", tc.scope, id)
			testutil.FailErr(t, "set scope", err)
			if tc.started {
				f.admit(t, id, "active", api.WorkerStatusRunning)
			}
			if tc.damaged {
				_, err = f.db.ExecContext(t.Context(), "UPDATE workers SET files_json='[null]' WHERE id=?", id)
				testutil.FailErr(t, "damage files", err)
			}
			f.source.Reader.Readiness = func(context.Context, workerrecords.Actor, string) (workerstate.RecoveryCause, error) {
				if tc.recovery {
					return workerstate.RecoveryNeeded, nil
				}
				return workerstate.NoRecovery, nil
			}
			board, err := f.source.Board(t.Context(), "coord")
			testutil.FailErr(t, "board", err)
			reason := api.WorkerStateReasonRecoveryRequired
			if tc.damaged {
				reason = api.WorkerStateReasonInstructionsUnreadable
			}
			if len(board) != 1 || board[0].Reason != reason || board[0].WorkspaceState != tc.want {
				t.Fatalf("board=%+v want workspace=%s reason=%s", board, tc.want, reason)
			}
			w, err := f.records.WorkerIdentity(t.Context(), f.coord, id)
			testutil.FailErr(t, "worker", err)
			snap, err := f.source.Reader.Read(t.Context(), f.coord, w)
			testutil.FailErr(t, "facts", err)
			if (snap.Facts.Recovery != workerstate.NoRecovery) != tc.recovery {
				t.Fatalf("workspace recovery=%v", snap.Facts.Recovery)
			}
		})
	}
}

func TestRosterWorkspaceStateReadFailureAndReleasedIsolatedReader(t *testing.T) {
	t.Run("failed ReadTask propagates error instead of unreadable state", func(t *testing.T) {
		f := newFixture(t)
		workerID := f.worker(t, "writer", "implementer")
		f.admit(t, workerID, "job-err", api.WorkerStatusRunning)
		readErr := errors.New("sqlite busy")
		f.source.Reader.Jobs = failingJobs{err: readErr}
		if _, err := f.source.Board(t.Context(), "coord"); !errors.Is(err, readErr) {
			t.Fatalf("Board() err = %v, want %v", err, readErr)
		}
	})

	t.Run("settled isolated reader with released folder is not reported as retained", func(t *testing.T) {
		f := newFixture(t)
		child := "child-iso-done"
		_, err := f.db.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
			VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'explorer', ?, ?, ?, 'coord', NULL)`, child, testdbseed.DefaultProjectID, now(), now(), now())
		testutil.FailErr(t, "insert child", err)
		w, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-iso-done"}, workerrecords.WorkerSpec{
			Name: "iso-done", AgentType: "explorer", ScopeMode: workerrecords.ScopeRead, Charter: api.WorkerTaskCharter{Goal: "inspect"}, ChildSessionID: child,
		})
		testutil.FailErr(t, "create worker", err)
		svcs := worker.NewSQLServices(f.db, 1)
		f.source.Reader.Jobs = svcs.Tasks
		jobID, err := svcs.Queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
			ParentSessionID: "coord", ChildSessionID: child, AgentType: "explorer", Prompt: "inspect", Brief: "inspect",
			Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, WorkerFolders: api.WorkerFolders{IsolatedWorkspace: true},
		})
		testutil.FailErr(t, "enqueue job", err)
		_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-iso-done"}, w.WorkerID, workerrecords.RoundSpec{JobID: jobID, ExecutionTarget: "local"})
		testutil.FailErr(t, "admit round", err)
		claimed, err := svcs.Queue.ClaimNext(t.Context(), worker.ClaimRequest{ClaimedBy: "fixture", ExecutionTarget: api.ExecutionTargetLocal})
		testutil.FailErr(t, "claim job", err)
		won, err := svcs.Queue.Complete(t.Context(), claimed, api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete), Summary: "done"})
		testutil.FailErr(t, "complete job", err)
		if !won {
			t.Fatal("the job did not complete")
		}
		board, err := f.source.Board(t.Context(), "coord")
		testutil.FailErr(t, "board", err)
		if len(board) != 1 || board[0].WorkspaceState != "" || board[0].WorkspaceLabel != "" {
			t.Fatalf("released isolated reader = %+v, want empty workspace state/label", board)
		}
	})

	t.Run("real TaskReads reports preparing while ClaimWorkerBranch copy is running", func(t *testing.T) {
		f := newFixture(t)
		projDir := t.TempDir()
		testutil.FailErr(t, "write project file", os.WriteFile(filepath.Join(projDir, "main.go"), []byte("package main\n"), 0o600))
		projects := project.NewSQLRegistry(f.db)
		proj, err := projecttest.CreateWithRoot(t.Context(), projects, projDir)
		testutil.FailErr(t, "create project", err)
		testdbseed.InsertSession(t, f.db, "coord-prep", proj.ID)

		svcs := worker.NewSQLServices(f.db, 2)
		dataDir := db.DataDir(f.db)
		svcs.Queue.Branches.SetProjectStore(projects)
		svcs.Queue.Branches.SetBaselineStore(workspacebaseline.New(f.db, sourceblob.New(filepath.Join(dataDir, "source-content")), filepath.Join(dataDir, "worker-baselines")))

		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		mgr := workspace.NewManager(filepath.Join(dataDir, "worker-branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{
			CloneFile: func(src, dst string) (bool, error) {
				if filepath.Base(src) == "main.go" && filepath.Base(dst) == "main.go" {
					once.Do(func() { close(entered) })
					<-release
				}
				return false, nil
			},
		})
		svcs.Queue.Branches.SetWorkerWorkspaceManager(mgr)
		svcs.Queue.Branches.SetWorkerLanes(&worker.WorkerLanes{Lanes: workerlane.New(mgr, f.records), Records: f.records})
		f.source.Reader.Jobs = svcs.Tasks

		childID := "child-prep-real"
		_, err = f.db.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
			VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord-prep', 'implementer', ?, ?, ?, 'coord-prep', NULL)`, childID, proj.ID, now(), now(), now())
		testutil.FailErr(t, "insert child", err)
		coord := workerrecords.Actor{SessionID: "coord-prep", Role: workerrecords.RoleCoordinator, PrincipalID: "coord-prep"}
		w, err := f.records.CreateWorker(t.Context(), coord, workerrecords.Op{ID: "w-prep"}, workerrecords.WorkerSpec{
			Name: "prep-real", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, Charter: api.WorkerTaskCharter{Goal: "edit"}, ChildSessionID: childID,
		})
		testutil.FailErr(t, "create worker", err)
		jobID, err := svcs.Queue.EnqueueWithProjectID(t.Context(), proj.ID, api.WorkerTask{
			ParentSessionID: "coord-prep", ChildSessionID: childID, AgentType: "implementer",
			Prompt: "edit", Brief: "edit", WorkspacePath: projDir, WorkspaceRootID: proj.Roots[0].ID,
			Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"main.go"}},
		})
		testutil.FailErr(t, "enqueue job", err)
		_, err = f.records.AdmitRound(t.Context(), coord, workerrecords.Op{ID: "r-prep"}, w.WorkerID, workerrecords.RoundSpec{JobID: jobID, ExecutionTarget: "local"})
		testutil.FailErr(t, "admit round", err)

		claimErrCh := make(chan error, 1)
		go func() {
			_, cErr := svcs.Queue.Branches.ClaimWorkerBranch(t.Context(), jobID)
			claimErrCh <- cErr
		}()
		select {
		case <-entered:
		case cErr := <-claimErrCh:
			t.Fatalf("ClaimWorkerBranch returned before CloneFile: %v", cErr)
		}
		board, bErr := f.source.Board(t.Context(), "coord-prep")
		close(release)
		testutil.FailErr(t, "ClaimWorkerBranch", <-claimErrCh)
		testutil.FailErr(t, "Board during preparation", bErr)
		if len(board) != 1 || board[0].WorkspaceState != api.WorkerRosterWorkspaceStatePreparing {
			t.Fatalf("board during real copy = %+v, want preparing", board)
		}
	})
}
