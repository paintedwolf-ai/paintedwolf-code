package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/orchestration/orchestrationtest"
	"github.com/lycaon/lycaon/internal/recordcommits"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/session/workeradmission/admissiontest"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerplan/plantest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

type workerToolsFixture struct {
	lanes      *WorkerLanes
	db         *db.Store
	queue      *SQLQueue
	promotions *PromotionStore
	records    *workerrecords.Store
	decisions  sessiondecisions.Store
	rowHost    RowHost
	coord      workerrecords.Actor
	workerID   string
	root       string
	ops        *workerops.Service
}

func newWorkerToolsFixture(t *testing.T) *workerToolsFixture {
	t.Helper()
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "coord", testdbseed.DefaultProjectID)
	now := timelayout.Format(time.Now().UTC())
	_, err := database.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('child', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'repo-researcher', ?, ?, ?, 'coord', NULL)`, testdbseed.DefaultProjectID, now, now, now)
	testutil.FailErr(t, "insert child", err)
	services := NewSQLServices(database, 1)
	f := &workerToolsFixture{
		db: database, queue: services.Queue, promotions: services.Promotions, records: workerrecords.New(database),
		decisions: sessiondecisions.NewSQL(database),
		coord:     workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"},
		root:      t.TempDir(),
	}
	testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, "root-id", f.root)
	w, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{
		Name: "surveyor", AgentType: "repo-researcher", ScopeMode: "read", ChildSessionID: "child",
	})
	testutil.FailErr(t, "create worker", err)
	f.workerID = w.WorkerID
	f.ops = &workerops.Service{Coordination: admissiontest.Allow(),
		Reader:           workerops.Reader{Records: f.records, Jobs: f.queue.reads, Decisions: f.decisions},
		Agents:           prompts.AgentMutationCapable,
		ResumeReadyWaits: func(context.Context) (int, error) { return 0, nil },
	}
	manager := workspace.NewManager(t.TempDir(), workspace.HostSelector(), workspace.Filesystem{})
	f.lanes = &WorkerLanes{Lanes: workerlane.New(manager, f.records), Records: f.records, State: workerlane.NewM14State(services.Tasks)}
	f.queue.Branches.SetWorkerLanes(f.lanes)
	plan := plantest.New(t, plantest.Deps(f.records))
	f.rowHost = RowHost{
		DB: f.db, Queue: f.queue,
		Starts: StartDeps{Coordination: admissiontest.Allow(), Lanes: f.lanes, Queue: f.queue, Tasks: f.queue.reads, Agents: orchestrationtest.Registry(t),
			Workers: DefaultWorkersConfig(), WorkerRecords: f.records, Reviews: f.ops, Plan: plan, ComposePrompt: testComposePrompt},
		Stops:  StopDeps{Cancel: &CancelService{Queue: f.queue, Tasks: f.queue.reads}, Workers: f.ops},
		Rounds: &NextRounds{Lanes: f.lanes, Ops: f.ops, Queue: f.queue, Tasks: f.queue.reads, Workers: DefaultWorkersConfig(), Plan: plan, ComposePrompt: testComposePrompt},
	}
	return f
}

// deliver runs one round on jobID to a complete report.

func testComposePrompt(_ context.Context, _ tools.ToolContext, _ string, brief api.WorkerTaskCharter, task *api.WorkerTask, _ *reviewcoverage.Binding) (string, error) {
	if task != nil && task.Prompt != "" {
		return task.Prompt, nil
	}
	return brief.Goal, nil
}
func (f *workerToolsFixture) deliver(t *testing.T, jobID string) { f.deliverWith(t, jobID, "") }

// deliverWith delivers a round whose changes published checkpoint; a
// non-empty checkpoint leaves its changes pending.
func (f *workerToolsFixture) deliverWith(t *testing.T, jobID, checkpoint string) {
	t.Helper()
	var scope *api.TaskScope
	if checkpoint != "" {
		scope = &api.TaskScope{Mode: api.TaskScopeModeWrite}
	}
	testutil.FailErr(t, "insert job", f.queue.store.InsertTask(t.Context(), api.WorkerTask{
		ID: jobID, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
		AgentType: "repo-researcher", Status: api.WorkerStatusRunning, ExecutionTarget: api.ExecutionTargetLocal,
		Scope: scope, Prompt: "survey", Brief: "survey",
	}))
	_, err := f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-" + jobID}, f.workerID, workerrecords.RoundSpec{JobID: jobID, ExecutionTarget: "local"})
	testutil.FailErr(t, "admit", err)
	if checkpoint != "" {
		root := filepath.Join(testbaseline.DataDir(t, f.db), "worker-branches", "lane.1")
		bound, err := f.queue.store.SetWorkerWorkspace(t.Context(), jobID, root, testbaseline.Durable(t, "root", f.db, jobID, t.TempDir()))
		if err != nil || !bound {
			t.Fatalf("bind workspace: bound=%v err=%v", bound, err)
		}
	}
	report, _ := json.Marshal(api.WorkerResult{Status: "complete", CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"}})
	now := timelayout.Format(time.Now().UTC())
	_, err = f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'complete', result_json = ?, completed_at = ? WHERE id = ?`, string(report), now, jobID)
	testutil.FailErr(t, "complete job", err)
	_, err = f.db.ExecContext(t.Context(), `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', ?)`, "result-"+jobID, jobID, now)
	testutil.FailErr(t, "insert result", err)
	testutil.FailErr(t, "mark outcome delivered", f.queue.MarkOutcomeDelivered(t.Context(), jobID))
	if checkpoint != "" {
		_, err = f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET merge_status = 'pending' WHERE id = ?`, jobID)
		testutil.FailErr(t, "pending changes", err)
	}
	n, err := db.New(f.db).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{
		SettledAt: db.NullString(now), CheckpointID: checkpoint, JobID: jobID,
	})
	testutil.FailErr(t, "settle", err)
	if n != 1 {
		t.Fatalf("settle %s touched %d rounds", jobID, n)
	}
}

// start inserts a worker, and instruct tells one what to do.
func (f *workerToolsFixture) start(t *testing.T, call string, args map[string]any) (recordcommits.RowResult, error) {
	t.Helper()
	return f.rowHost.Write(t, StartRow, f.callContext(call), args)
}

func (f *workerToolsFixture) instruct(t *testing.T, call string, args map[string]any) (recordcommits.RowResult, error) {
	t.Helper()
	tc := f.callContext(call)
	tc.Turn.TurnWorkerRoster = f.observedRoster(t)
	return f.rowHost.Write(t, InstructRow, tc, args)
}

func (f *workerToolsFixture) stop(t *testing.T, call, worker, reason string) (recordcommits.RowResult, error) {
	t.Helper()
	return f.rowHost.Write(t, StopRow, f.callContext(call), map[string]any{"worker": worker, "reason": reason})
}

func (f *workerToolsFixture) callContext(call string) tools.ToolContext {
	return tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "coord", ProjectID: testdbseed.DefaultProjectID, ToolCallID: call},
		Source:   tools.InvocationSource{ActiveRootID: "root-id", Roots: []projectroot.RootRef{{ID: "root-id", Path: f.root, IsPrimary: true}}},
	}
}

func (f *workerToolsFixture) state(t *testing.T, worker string) string {
	t.Helper()
	view, err := f.ops.WorkerView(t.Context(), f.coord, worker)
	testutil.FailErr(t, "read the worker", err)
	return string(view.State)
}

// shelve sets a result's changes aside by a row.
func (f *workerToolsFixture) shelve(t *testing.T, call, handle, reason string) (string, error) {
	t.Helper()
	return decideByRow(t, f.db, nil, f.ops, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "coord", ToolCallID: call}},
		recordrelations.Shelvings, map[string]any{"overlay_id": handle, "reason": reason})
}

func (f *workerToolsFixture) observedRoster(t *testing.T) tools.TurnWorkerRoster {
	t.Helper()
	aff, err := f.ops.Reader.SessionAffordances(t.Context(), f.coord)
	testutil.FailErr(t, "observe worker roster", err)
	return tools.TurnWorkerRoster{Known: true, Rounds: aff.ObservedRounds}
}

// One instruction turns the delivered surveyor into the implementer on the same
// child session, and accounts for the result that it answers.
func TestAnInstructionStartsTheNextRound(t *testing.T) {
	f := newWorkerToolsFixture(t)
	f.deliver(t, "job-1")
	row, err := f.instruct(t, "call-1", map[string]any{"worker_id": "surveyor", "text": "implement the fix you found", "agent_type": "implementer"})
	testutil.FailErr(t, "instruct", err)
	var receipt workerops.Receipt
	testutil.FailErr(t, "decode", json.Unmarshal(row.Facts, &receipt))
	if row.Outcome != string(recordrelations.InstructStarted) || row.Round != 2 || receipt.Accounted != "result-job-1" {
		t.Fatalf("row = %+v receipt = %+v", row, receipt)
	}
	job, ok := f.queue.reads.Get(row.JobID)
	if !ok || job.ChildSessionID != "child" || job.AgentType != "implementer" || job.EffectiveScope().Mode != api.TaskScopeModeWrite || job.Prompt != "implement the fix you found" {
		t.Fatalf("job = %+v", job)
	}
	if n := countJobs(t, f.db); n != 2 {
		t.Fatalf("jobs = %d, want 2", n)
	}
}

// The next round's prompt is composed from the new goal or else the standing
// one. Without a prompt nothing starts.
func TestAnInstructionComposesTheNextPrompt(t *testing.T) {
	const standing = "Map the parser"
	for name, tc := range map[string]struct {
		goal, want string
		fails      bool
	}{
		"standing goal": {want: standing},
		"new goal":      {goal: "Audit error handling paths", want: "Audit error handling paths"},
		"no prompt":     {fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWorkerToolsFixture(t)
			f.deliver(t, "job-1")
			_, err := f.records.SetCharter(t.Context(), f.coord, workerrecords.Op{ID: "charter"}, f.workerID, api.WorkerTaskCharter{Goal: standing, DoneWhen: []string{"Entry points listed"}})
			testutil.FailErr(t, "set charter", err)
			f.rowHost.Rounds.ComposePrompt = func(_ context.Context, _ tools.ToolContext, agent string, charter api.WorkerTaskCharter, task *api.WorkerTask, _ *reviewcoverage.Binding) (string, error) {
				if tc.fails {
					return "", errors.New("prompt renderer unavailable")
				}
				return fmt.Sprintf("[%s] %s :: %s", agent, charter.Goal, task.Prompt), nil
			}
			args := map[string]any{"worker_id": "surveyor", "text": "Start with parser.go"}
			if tc.goal != "" {
				args["goal"] = tc.goal
			}
			row, err := f.instruct(t, "call-1", args)
			if tc.fails {
				if err == nil || countJobs(t, f.db) != 1 {
					t.Fatalf("without a prompt: %+v, %v, %d jobs", row, err, countJobs(t, f.db))
				}
				return
			}
			testutil.FailErr(t, "instruct", err)
			if job, ok := f.queue.reads.Get(row.JobID); !ok || job.Prompt != "[repo-researcher] "+tc.want+" :: Start with parser.go" {
				t.Fatalf("job = %+v", job)
			}
		})
	}
}

// A working worker gets the instruction as a message, and no other round.
func TestAnInstructionToAWorkingWorkerIsQueued(t *testing.T) {
	f := newWorkerToolsFixture(t)
	startRunningRound(t, f, "job-running")
	row, err := f.instruct(t, "call-queued", map[string]any{"worker_id": "surveyor", "text": "also check imports"})
	testutil.FailErr(t, "instruct", err)
	if row.Outcome != string(recordrelations.InstructQueued) || countJobs(t, f.db) != 1 {
		t.Fatalf("row = %+v (jobs %d)", row, countJobs(t, f.db))
	}
}

// The last round before the spend limit starts nothing new, but what a working
// worker is told costs no round.
func TestTheSpendLimitHoldsOnlyNewRounds(t *testing.T) {
	for name, working := range map[string]bool{"working": true, "between rounds": false} {
		t.Run(name, func(t *testing.T) {
			f := newWorkerToolsFixture(t)
			if working {
				startRunningRound(t, f, "job-1")
			} else {
				f.deliver(t, "job-1")
			}
			tc := f.callContext("call-last")
			tc.Turn.TurnWorkerRoster = f.observedRoster(t)
			tc.Turn.SpendWindDown = true
			_, err := f.rowHost.Write(t, InstructRow, tc, map[string]any{"worker_id": "surveyor", "text": "also check imports"})
			if working {
				testutil.FailErr(t, "instruct", err)
			} else {
				wantReject(t, err, policycode.SpendLimitHoldsWorkers.String())
			}
			if countJobs(t, f.db) != 1 {
				t.Fatalf("the instruction left %d jobs", countJobs(t, f.db))
			}
		})
	}
}

// The rules judge an instruction by the agent of its worker, which the row may
// leave out. One that begins a round needs what a start of that agent needs.
func TestAnInstructionIsJudgedByItsWorker(t *testing.T) {
	refused := errors.New("no worker may start here")
	for name, tc := range map[string]struct {
		working bool
		agent   string
		judged  []string
	}{
		"a working worker":   {working: true, judged: []string{"instructions.insert repo-researcher"}},
		"a further round":    {judged: []string{"instructions.insert repo-researcher", "workers.insert repo-researcher"}},
		"a round that edits": {agent: "implementer", judged: []string{"instructions.insert implementer", "workers.insert implementer"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWorkerToolsFixture(t)
			if tc.working {
				startRunningRound(t, f, "job-1")
			} else {
				f.deliver(t, "job-1")
			}
			var judged []string
			f.rowHost.Rules = &rowRules{judge: func(_ context.Context, _ string, op recordrelations.WriteOperation, row map[string]any) error {
				judged = append(judged, fmt.Sprintf("%s %v", op.ID, row["agent_type"]))
				if op.Is(recordrelations.FactStartsWorker) {
					return refused
				}
				return nil
			}}
			args := map[string]any{"worker_id": "surveyor", "text": "go on"}
			if tc.agent != "" {
				args["agent_type"] = tc.agent
			}
			_, err := f.instruct(t, "call-1", args)
			if tc.working != (err == nil) {
				t.Errorf("instruct = %v", err)
			}
			if !slices.Equal(slices.Compact(judged), tc.judged) {
				t.Errorf("judged = %v, want %v", judged, tc.judged)
			}
			if n := countJobs(t, f.db); n != 1 {
				t.Errorf("the worker has %d rounds", n)
			}
		})
	}
}

// A running round is asked to stop, and one still in line never runs.
func TestAStopEndsTheRoundOrAsksItTo(t *testing.T) {
	for status, want := range map[api.WorkerStatus]api.WorkerStatus{
		api.WorkerStatusRunning: api.WorkerStatusRunning, api.WorkerStatusPending: api.WorkerStatusCanceled,
	} {
		t.Run(string(status), func(t *testing.T) {
			f := newWorkerToolsFixture(t)
			startRunningRound(t, f, "job-1")
			_, err := f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET status = ? WHERE id = 'job-1'`, string(status))
			testutil.FailErr(t, "set the job's status", err)
			row, err := f.stop(t, "call-1", "surveyor", "changing plan")
			testutil.FailErr(t, "stop", err)
			stop, err := f.records.JobStop(t.Context(), "job-1")
			testutil.FailErr(t, "read the stop", err)
			job, ok := f.queue.reads.Get("job-1")
			if row.Outcome != workerStopping || stop == nil || stop.Reason != "changing plan" || !ok || job.Status != want {
				t.Fatalf("row = %+v stop = %+v job = %+v, want %s", row, stop, job, want)
			}
		})
	}
}

// An instruction is for the round that the turn was shown. Any other state of
// the worker, or an unreadable one, refuses it and changes nothing.
func TestAnInstructionNeedsTheRoundItsTurnSaw(t *testing.T) {
	saw := func(rounds map[string]int64) tools.TurnWorkerRoster {
		return tools.TurnWorkerRoster{Known: true, Rounds: rounds}
	}
	for name, tc := range map[string]struct {
		roster   tools.TurnWorkerRoster
		reason   workerops.StaleRoundReason
		expected int64
	}{
		"before its first round": {saw(map[string]int64{"surveyor": 0}), workerops.StaleRoundChanged, 0},
		"an earlier round":       {saw(map[string]int64{"surveyor": 1}), workerops.StaleRoundChanged, 1},
		"not shown":              {saw(map[string]int64{}), workerops.StaleRoundUnobserved, 0},
		"no roster":              {tools.TurnWorkerRoster{}, workerops.StaleRoundUnreadable, 0},
		"unreadable":             {tools.TurnWorkerRoster{Unreadable: true, Known: true, Rounds: map[string]int64{"surveyor": 2}}, workerops.StaleRoundUnreadable, 0},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWorkerToolsFixture(t)
			f.deliver(t, "job-1")
			f.deliver(t, "job-2")
			call := f.callContext("call-1")
			call.Turn.TurnWorkerRoster = tc.roster
			_, err := f.rowHost.Write(t, InstructRow, call, map[string]any{"worker_id": "surveyor", "text": "continue"})
			wantReject(t, err, policycode.InstructWorkerStaleRound.String())
			data := toolrejection.AsToolReject(err).Data
			if data["reason"] != string(tc.reason) || data["expected_round"] != tc.expected || data["actual_round"] != int64(2) {
				t.Errorf("refusal data = %v", data)
			}
			if countJobs(t, f.db) != 2 {
				t.Errorf("the refused instruction left %d jobs", countJobs(t, f.db))
			}
			gc := oar.NewGuardContext()
			gc.ObservationData = data
			facts, err := oar.ProjectActivation(gc)
			testutil.FailErr(t, "project the refusal", err)
			for _, key := range []string{"expected_round", "actual_round"} {
				if facts["paintedwolf."+key] != data[key] {
					t.Errorf("the refusal lost %s", key)
				}
			}
		})
	}
}

func countJobs(t *testing.T, database *db.Store) int {
	t.Helper()
	var n int
	testutil.FailErr(t, "count", database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM worker_jobs`).Scan(&n))
	return n
}

func TestWorkerToolRejections(t *testing.T) {
	f := newWorkerToolsFixture(t)
	_, err := f.instruct(t, "call-1", map[string]any{"worker_id": "nobody", "text": "go"})
	wantReject(t, err, "WORKER_NAME_UNKNOWN")
	f.deliver(t, "job-1")
	_, err = f.instruct(t, "call-2", map[string]any{"worker_id": "surveyor", "text": "go", "agent_type": "no-such-agent"})
	wantReject(t, err, "WORKER_TYPE_UNAVAILABLE")
	_, err = f.shelve(t, "call-3", "result-job-1", "later")
	wantReject(t, err, "RESULT_CHANGES_NOT_ADMITTED")
	changeData := rejectData(err)
	if changeData == nil || changeData["result_change"] != "none" || changeData["later_round_unsettled"] != false || changeData["promotion_in_flight"] != false {
		t.Fatalf("RESULT_CHANGES_NOT_ADMITTED data = %v, want result_change=none later_round_unsettled=false promotion_in_flight=false", changeData)
	}
	_, err = f.shelve(t, "call-4", "result-missing", "later")
	wantReject(t, err, "RESULT_HANDLE_UNKNOWN")

	_, err = f.instruct(t, "call-5", map[string]any{"worker_id": "surveyor", "text": "keep going"})
	testutil.FailErr(t, "start round", err)
	job := latestJob(t, f.db)
	if _, putErr := f.decisions.Put(t.Context(), api.WorkerDecisionRequest{ChildSessionID: "child", WorkerID: job, Question: "which?"}); putErr != nil {
		testutil.FailErr(t, "put decision", putErr)
	}
	_, err = f.instruct(t, "call-6", map[string]any{"worker_id": "surveyor", "text": "also this"})
	wantReject(t, err, "INSTRUCT_WORKER_ASKING")
	// The card's next step answers the question it names.
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Data["worker"] != "surveyor" || reject.Data["job_id"] != nil {
		t.Fatalf("refusal data = %v, want the worker and no job", reject.Data)
	}
	// Oversized instruction to a working worker is refused with WORKER_MESSAGE_TOO_LARGE and stores nothing.
	testutil.FailErr(t, "end decision", db.New(f.db).DeleteWorkerDecisionByJob(t.Context(), job))
	_, err = f.instruct(t, "call-7", map[string]any{
		"worker_id": "surveyor",
		"text":      strings.Repeat("x", workerrecords.MaxMessageBodyBytes+1),
	})
	wantReject(t, err, "WORKER_MESSAGE_TOO_LARGE")
	overReject := toolrejection.AsToolReject(err)
	if overReject == nil || overReject.Data["rejection_field"] != "text" || overReject.Data["cap"] != workerrecords.MaxMessageBodyBytes {
		t.Fatalf("oversized refusal data = %+v", overReject)
	}
}

func latestJob(t *testing.T, database *db.Store) string {
	t.Helper()
	var id string
	testutil.FailErr(t, "latest job", database.QueryRowContext(t.Context(), `SELECT job_id FROM worker_rounds ORDER BY ordinal DESC LIMIT 1`).Scan(&id))
	return id
}

func wantReject(t *testing.T, err error, code string) {
	t.Helper()
	if reject := toolrejection.AsToolReject(err); reject != nil && reject.Code.String() == code {
		return
	}
	var refused *recordrelations.RequestRefusedError
	if errors.As(err, &refused) && refused.Code.String() == code {
		return
	}
	t.Fatalf("err = %v, want %s", err, code)
}

func rejectData(err error) map[string]any {
	if reject := toolrejection.AsToolReject(err); reject != nil {
		return reject.Data
	}
	var refused *recordrelations.RequestRefusedError
	if errors.As(err, &refused) {
		return refused.Data
	}
	return nil
}

// The job's result and its round's settlement commit together: a finished
// instruction round leaves the worker delivered, a failed one failed.
func TestJobOutcomeSettlesItsRound(t *testing.T) {
	for _, tc := range []struct {
		name  string
		end   func(t *testing.T, f *workerToolsFixture, claimed *api.WorkerTask)
		state string
	}{
		{"complete", func(t *testing.T, f *workerToolsFixture, claimed *api.WorkerTask) {
			won, err := f.queue.Complete(t.Context(), claimed, api.WorkerResult{Status: "complete", CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"}})
			if err != nil || !won {
				t.Fatalf("complete: won=%v err=%v", won, err)
			}
		}, "delivered"},
		{"failed", func(t *testing.T, f *workerToolsFixture, claimed *api.WorkerTask) {
			won, err := f.queue.Fail(t.Context(), claimed, errors.New("provider gone"))
			if err != nil || !won {
				t.Fatalf("fail: won=%v err=%v", won, err)
			}
		}, "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWorkerToolsFixture(t)
			f.deliver(t, "job-1")
			_, err := f.instruct(t, "call-1", map[string]any{"worker_id": "surveyor", "text": "check the encoder"})
			testutil.FailErr(t, "instruct", err)
			claimed, err := f.queue.ClaimNext(t.Context(), ClaimRequest{ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
			testutil.FailErr(t, "claim", err)
			if claimed == nil || claimed.ID != latestJob(t, f.db) {
				t.Fatalf("claimed %+v", claimed)
			}
			tc.end(t, f, claimed)
			if state := f.state(t, "surveyor"); state != tc.state {
				t.Fatalf("state = %s, want %s", state, tc.state)
			}
		})
	}
}

// Rejecting a result's changes records the rejection and accounts for it in
// the transaction that rejects them; a stacked result orphaned with it loses
// its changes without being accounted for.
func TestRejectionDisposesTheResult(t *testing.T) {
	f := newWorkerToolsFixture(t)
	f.deliverWith(t, "job-1", "checkpoint-1")
	testutil.FailErr(t, "reject", f.queue.store.SetMergeStatuses(t.Context(), []MergeStatusUpdate{{JobID: "job-1", Status: api.WorkerMergeStatusRejected}}))
	ds, err := f.records.Dispositions(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "dispositions", err)
	if len(ds) != 1 || ds[0].ChangeState != workerrecords.ChangeRejected || ds[0].AccountedAt == "" {
		t.Fatalf("dispositions = %+v", ds)
	}
	if state := f.state(t, "surveyor"); state != "idle" {
		t.Fatalf("after rejection: %s", state)
	}
}

// Shelved changes ask for no promotion: they leave the pending list that
// gates closing the batch and selects the promotion surface.
func TestShelvedChangesLeavePendingPromotion(t *testing.T) {
	f := newWorkerToolsFixture(t)
	testutil.FailErr(t, "insert job", f.queue.store.InsertTask(t.Context(), api.WorkerTask{
		ID: "job-1", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
		AgentType: "implementer", Status: api.WorkerStatusRunning, ExecutionTarget: api.ExecutionTargetLocal,
		Prompt: "fix", Brief: "fix", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}, OverlayID: "job-1",
	}))
	root := filepath.Join(testbaseline.DataDir(t, f.db), "worker-branches", "job-1")
	bound, err := f.queue.store.SetWorkerWorkspace(t.Context(), "job-1", root, testbaseline.Durable(t, "root", f.db, "job-1", t.TempDir()))
	if err != nil || !bound {
		t.Fatalf("bind workspace: bound=%v err=%v", bound, err)
	}
	_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit"}, f.workerID, workerrecords.RoundSpec{JobID: "job-1", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit", err)
	now := timelayout.Format(time.Now().UTC())
	report, _ := json.Marshal(api.WorkerResult{Status: "complete", CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"}})
	_, err = f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'complete', merge_status = 'pending', result_json = ?, completed_at = ? WHERE id = 'job-1'`, string(report), now)
	testutil.FailErr(t, "complete", err)
	_, err = f.db.ExecContext(t.Context(), `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES ('result-job-1', 'job-1', 'complete', ?)`, now)
	testutil.FailErr(t, "result", err)
	n, err := db.New(f.db).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{
		SettledAt: db.NullString(now), CheckpointID: "checkpoint-1", JobID: "job-1",
	})
	testutil.FailErr(t, "settle", err)
	if n != 1 {
		t.Fatalf("settle job-1 touched %d rounds", n)
	}

	pending, err := f.queue.reads.OpenResults(t.Context(), testdbseed.DefaultProjectID, "coord", "")
	testutil.FailErr(t, "pending before", err)
	if len(pending) != 1 {
		t.Fatalf("pending before shelving = %d", len(pending))
	}
	_, err = f.shelve(t, "call-1", "result-job-1", "waits for the API freeze")
	testutil.FailErr(t, "shelve", err)
	pending, err = f.queue.reads.OpenResults(t.Context(), testdbseed.DefaultProjectID, "coord", "")
	testutil.FailErr(t, "pending after", err)
	if len(pending) != 0 {
		t.Fatalf("shelved changes still pending: %+v", pending)
	}
}

// A consumer waits on its producer worker's latest round: sending the
// producer back holds the consumer until the new round delivers.
func TestPrerequisiteFollowsTheProducersLatestRound(t *testing.T) {
	f := newWorkerToolsFixture(t)
	f.deliver(t, "job-1")
	testutil.FailErr(t, "insert consumer", f.queue.store.InsertTask(t.Context(), api.WorkerTask{
		ID: "job-c", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord",
		AgentType: "repo-researcher", Status: api.WorkerStatusPending, ExecutionTarget: api.ExecutionTargetLocal,
		Prompt: "use the survey", Brief: "use the survey", AfterWorkers: []string{"job-1"},
	}))
	ready := func() bool {
		t.Helper()
		task, found, err := f.queue.reads.ReadTask(t.Context(), "job-c")
		testutil.FailErr(t, "read dependent job", err)
		if !found || len(task.Dependencies) != 1 || task.Dependencies[0].WorkerID != "job-1" {
			t.Fatalf("missing declared producer: %+v", task)
		}
		return task.Dependencies[0].State == api.WorkerDependencyStateReady
	}
	if !ready() {
		t.Fatal("consumer of a delivered producer not runnable")
	}
	_, err := f.instruct(t, "call-1", map[string]any{"worker_id": "surveyor", "text": "recheck the encoder"})
	testutil.FailErr(t, "send back", err)
	round2 := latestJob(t, f.db)
	if ready() {
		t.Fatal("consumer ready while producer works")
	}
	if _, err := f.queue.Branches.ClaimWorkerBranch(t.Context(), "job-c"); !errors.Is(err, ErrWorkerPrerequisitesPending) {
		t.Fatalf("branch claim while the producer works: err = %v", err)
	}
	claimed, err := f.queue.ClaimNext(t.Context(), ClaimRequest{ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim producer", err)
	if claimed.ID != round2 {
		t.Fatalf("claimed %s instead of %s", claimed.ID, round2)
	}
	won, err := f.queue.Complete(t.Context(), claimed, api.WorkerResult{Status: "complete", CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"}})
	if err != nil || !won {
		t.Fatalf("complete producer: won=%v err=%v", won, err)
	}
	if !ready() {
		t.Fatal("consumer still held after its producer delivered again")
	}
	if _, err := f.queue.Branches.ClaimWorkerBranch(t.Context(), "job-c"); err != nil {
		t.Fatalf("branch claim after the producer delivered again: %v", err)
	}
}

// A start makes a named record with the job as its first round, bound to the
// child session the job spawns. A name in use is refused before anything is
// enqueued.
func TestAStartMakesANamedWorker(t *testing.T) {
	f := newWorkerToolsFixture(t)
	gate := admissiontest.Allow()
	f.rowHost.Starts.Coordination = gate

	args := map[string]any{"agent_type": "repo-researcher", "name": "scout", "scope": map[string]any{"mode": "read"},
		"brief": map[string]any{"goal": "Map the parser", "done_when": []any{"Entry points listed"}}}
	for _, denyWorker := range []bool{false, true} {
		gate.Allows = func(_ context.Context, session, _ string, worker bool) (bool, bool) {
			return denyWorker != worker, session == f.coord.SessionID
		}
		_, err := f.start(t, "call-0", args)
		wantReject(t, err, policycode.CoordinationRecordsProfileRequired.String())
		if countJobs(t, f.db) != 0 {
			t.Fatalf("dispatch despite missing coordination reads (worker=%t)", denyWorker)
		}
	}
	gate.Allows = admissiontest.Allow().Allows
	started, err := f.start(t, "call-1", args)
	testutil.FailErr(t, "start", err)
	w, err := f.records.Resolve(t.Context(), f.coord, "scout")
	testutil.FailErr(t, "resolve", err)
	rounds, err := f.records.Rounds(t.Context(), f.coord, w.ID)
	testutil.FailErr(t, "rounds", err)
	charter := api.WorkerTaskCharter{Goal: "Map the parser", DoneWhen: []string{"Entry points listed"}}
	if len(rounds) != 1 || rounds[0].JobID != started.JobID || w.ScopeMode != "read" ||
		!reflect.DeepEqual(w.Charter, charter) {
		t.Fatalf("worker = %+v rounds = %+v", w, rounds)
	}

	now := timelayout.Format(time.Now().UTC())
	_, err = f.db.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('scout-child', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'repo-researcher', ?, ?, ?, 'coord', NULL)`, testdbseed.DefaultProjectID, now, now, now)
	testutil.FailErr(t, "insert child", err)
	testutil.FailErr(t, "spawn child", f.queue.store.SetChildSessionID(t.Context(), started.JobID, "scout-child"))
	w, err = f.records.Resolve(t.Context(), f.coord, "scout")
	testutil.FailErr(t, "resolve again", err)
	if w.ChildSessionID != "scout-child" {
		t.Fatalf("worker child = %q", w.ChildSessionID)
	}

	_, err = f.start(t, "call-2", args)
	wantReject(t, err, policycode.TaskWorkerNameTaken.String())
	view, viewErr := f.ops.WorkerView(t.Context(), f.coord, "scout")
	testutil.FailErr(t, "read the worker that has the name", viewErr)
	if data := toolrejection.AsToolReject(err).Data; data["state"] != string(view.State) || data["worker_takes_instructions"] != view.Admits(workerstate.OpInstruct) || !view.Admits(workerstate.OpInstruct) {
		t.Fatalf("the refusal says %v, the worker is %+v", data, view)
	}
	if countJobs(t, f.db) != 1 {
		t.Fatal("a refused name enqueued a job")
	}
}

// Stopping names the worker: a working round is stopped, and a worker with
// nothing running is refused.
func TestWorkerCancelByName(t *testing.T) {
	f := newWorkerToolsFixture(t)
	f.deliver(t, "job-1")
	_, err := f.stop(t, "call-0", "surveyor", "")
	wantReject(t, err, "WORKER_CANCEL_NOT_RUNNING")
}

// Landing a worker's later round lands its earlier rounds' pending changes
// with it, since the worker's lane carried them forward; an earlier round
// already rejected stays rejected.
func TestLandingDisposesEarlierRoundsByAncestry(t *testing.T) {
	f := newWorkerToolsFixture(t)
	f.deliverWith(t, "job-1", "checkpoint-1")
	testutil.FailErr(t, "reject first", f.queue.store.SetMergeStatuses(t.Context(), []MergeStatusUpdate{{JobID: "job-1", Status: api.WorkerMergeStatusRejected}}))
	f.deliverWith(t, "job-2", "checkpoint-2")
	f.deliverWith(t, "job-3", "checkpoint-3")
	_, err := f.shelve(t, "call-shelve", "result-job-2", "later")
	testutil.FailErr(t, "shelve second", err)
	f.deliverWith(t, "job-4", "checkpoint-4")

	token, ok, err := f.queue.store.BeginMergeApply(t.Context(), "job-4")
	if err != nil || !ok {
		t.Fatalf("begin apply: ok=%v err=%v", ok, err)
	}
	testutil.FailErr(t, "land", f.queue.store.CommitPromotion(t.Context(), "job-4", token, PromotionCommit{Carried: []string{"job-2", "job-3"}}))

	ds, err := f.records.Dispositions(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "dispositions", err)
	states := map[string]string{}
	for _, d := range ds {
		states[d.ResultID] = d.ChangeState
	}
	want := map[string]string{
		"result-job-1": workerrecords.ChangeRejected, "result-job-2": workerrecords.ChangeLanded,
		"result-job-3": workerrecords.ChangeLanded, "result-job-4": workerrecords.ChangeLanded,
	}
	for id, state := range want {
		if states[id] != state {
			t.Fatalf("dispositions = %v, want %v", states, want)
		}
	}
	for _, job := range []string{"job-2", "job-3"} {
		task, ok := f.queue.reads.Get(job)
		if !ok || task.MergeStatus != api.WorkerMergeStatusMerged {
			t.Fatalf("%s merge status = %+v", job, task)
		}
	}
}

type reconstructible struct{}

func (reconstructible) VerifyCheckpointReconstructible(context.Context, string) (checkpoint.Manifest, error) {
	return checkpoint.Manifest{}, nil
}

// A stacked worker records its base in worker_dependencies, and FactsFor reads
// it for every round.
func TestStackedLaneStartsOnTheBaseResult(t *testing.T) {
	f := newWorkerToolsFixture(t)
	f.deliverWith(t, "job-1", "checkpoint-1")
	stacked, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-stacked"}, workerrecords.WorkerSpec{
		Name: "stacked", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, BaseResultID: "result-job-1",
	})
	testutil.FailErr(t, "create stacked worker", err)
	facts, err := f.lanes.Lanes.FactsFor(t.Context(), nil, nil, reconstructible{}, f.coord, stacked.WorkerID, workerlane.Assignment{Write: true})
	testutil.FailErr(t, "stacked facts", err)
	if facts.BaseResultID != "result-job-1" || facts.BaseCheckpoint != "checkpoint-1" || !facts.HasUnlandedBase() {
		t.Fatalf("stacked facts = %+v", facts)
	}
}

func TestLaneAssignmentUsesTheRecordedStart(t *testing.T) {
	for _, base := range []string{"", "job-unknown"} {
		f := newWorkerToolsFixture(t)
		task := api.WorkerTask{
			ID: "job", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
			AgentType: "implementer", Status: api.WorkerStatusRunning, ExecutionTarget: api.ExecutionTargetLocal,
			Prompt: "build", Brief: "build", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, BaseOverlayID: base},
		}
		testutil.FailErr(t, "insert job", f.queue.store.InsertTask(t.Context(), task))
		_, err := f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit"}, f.workerID, workerrecords.RoundSpec{JobID: task.ID, ExecutionTarget: "local"})
		testutil.FailErr(t, "admit", err)
		round, ok, err := f.records.RoundByJob(t.Context(), task.ID)
		if err != nil || !ok {
			t.Fatalf("read round: ok=%v err=%v", ok, err)
		}
		lanes := WorkerLanes{Records: f.records}
		a, err := lanes.assignment(t.Context(), f.coord, round)
		if base == "" {
			if err != nil || a.BaseJobID != "" || !a.Write {
				t.Fatalf("unstacked = %+v, %v", a, err)
			}
		} else if !errors.Is(err, workerlane.ErrStackedBaseUnavailable) {
			t.Fatalf("unknown base: %v", err)
		}
	}
}

// settleRound completes a running job and settles its round, changing nothing.
func (f *workerToolsFixture) settleRound(t *testing.T, workerID, jobID string) {
	t.Helper()
	report, _ := json.Marshal(api.WorkerResult{Status: "complete", CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"}})
	now := timelayout.Format(time.Now().UTC())
	_, err := f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'complete', result_json = ?, completed_at = ? WHERE id = ?`, string(report), now, jobID)
	testutil.FailErr(t, "complete job", err)
	_, err = f.db.ExecContext(t.Context(), `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', ?)`, "result-"+jobID, jobID, now)
	testutil.FailErr(t, "insert result", err)
	testutil.FailErr(t, "mark outcome delivered", f.queue.MarkOutcomeDelivered(t.Context(), jobID))
	n, err := db.New(f.db).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{SettledAt: db.NullString(now), JobID: jobID})
	if err == nil && n != 1 {
		t.Fatalf("settle %s touched %d rounds", jobID, n)
	}
	testutil.FailErr(t, "settle", err)
}

// A review binds the exact result it names and accounts for it; only a
// delivered result with changes can be reviewed, and the reviewer's later
// rounds keep that subject while its agent stays sealed.
func TestAStartBindsAReviewerToASealedResult(t *testing.T) {
	f := newWorkerToolsFixture(t)
	review := func(call, handle string, extra map[string]any) error {
		args := map[string]any{"agent_type": "repo-researcher", "name": "checker-" + call, "scope": map[string]any{"mode": "read"},
			"review_of": handle, "brief": map[string]any{"goal": "Review the change", "done_when": []any{"Findings reported"}}}
		for k, v := range extra {
			args[k] = v
		}
		_, err := f.start(t, call, args)
		return err
	}

	f.deliver(t, "job-0")
	wantReject(t, review("no-changes", "result-job-0", nil), policycode.ReviewOfNoChanges.String())
	f.deliverWith(t, "job-1", "cp-1")
	wantReject(t, review("unknown", "result-missing", nil), "RESULT_HANDLE_UNKNOWN")
	wantReject(t, review("write", "result-job-1", map[string]any{"agent_type": "implementer", "scope": map[string]any{"mode": "write"}}), "TOOL_ARGS_INVALID")
	wantReject(t, review("stacked", "result-job-1", map[string]any{"scope": map[string]any{"mode": "read", "base_overlay_id": "result-job-1"}}), "TOOL_ARGS_INVALID")
	if n := countJobs(t, f.db); n != 2 {
		t.Fatalf("a refused review enqueued work: %d jobs", n)
	}

	testutil.FailErr(t, "review", review("ok", "result-job-1", nil))
	reviewer, err := f.records.Resolve(t.Context(), f.coord, "checker-ok")
	testutil.FailErr(t, "resolve reviewer", err)
	rounds, err := f.records.Rounds(t.Context(), f.coord, reviewer.ID)
	testutil.FailErr(t, "reviewer rounds", err)
	subject, ok, err := rounds[0].Subject()
	testutil.FailErr(t, "read subject", err)
	if !ok || subject != (workerrecords.ReviewSubject{ResultID: "result-job-1", WorkerID: f.workerID, JobID: "job-1", CheckpointID: "cp-1"}) {
		t.Fatalf("subject = %+v ok=%v", subject, ok)
	}
	ds, err := f.records.Dispositions(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "dispositions", err)
	reviewedAccounted := false
	for _, d := range ds {
		reviewedAccounted = reviewedAccounted || (d.ResultID == "result-job-1" && d.AccountedAt != "")
	}
	if !reviewedAccounted {
		t.Fatalf("review did not account for its subject: %+v", ds)
	}

	// The reviewer's next round reads the same result; its agent is sealed.
	now := timelayout.Format(time.Now().UTC())
	_, err = f.db.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('checker-child', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'repo-researcher', ?, ?, ?, 'coord', NULL)`, testdbseed.DefaultProjectID, now, now, now)
	testutil.FailErr(t, "insert reviewer child", err)
	testutil.FailErr(t, "spawn reviewer child", f.queue.store.SetChildSessionID(t.Context(), rounds[0].JobID, "checker-child"))
	f.settleRound(t, reviewer.ID, rounds[0].JobID)
	_, err = f.instruct(t, "again", map[string]any{"worker_id": "checker-ok", "text": "check the tests too"})
	testutil.FailErr(t, "instruct reviewer", err)
	rounds, err = f.records.Rounds(t.Context(), f.coord, reviewer.ID)
	testutil.FailErr(t, "reviewer rounds", err)
	if next, ok, err := rounds[len(rounds)-1].Subject(); err != nil || len(rounds) != 2 || !ok || next != subject {
		t.Fatalf("second round subject = %+v", rounds)
	}
	f.settleRound(t, reviewer.ID, rounds[1].JobID)
	_, err = f.instruct(t, "become", map[string]any{"worker_id": "checker-ok", "text": "fix it", "agent_type": "implementer"})
	wantReject(t, err, "INSTRUCT_WORKER_AGENT_SEALED")

	// A result stays reviewable while its worker makes the next one.
	testutil.FailErr(t, "insert job", f.queue.store.InsertTask(t.Context(), api.WorkerTask{
		ID: "job-2", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
		AgentType: "repo-researcher", Status: api.WorkerStatusRunning, ExecutionTarget: api.ExecutionTargetLocal, Prompt: "more", Brief: "more",
	}))
	_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-job-2"}, f.workerID, workerrecords.RoundSpec{JobID: "job-2", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit", err)
	testutil.FailErr(t, "review while working", review("working", "result-job-1", nil))

	// Rejected changes leave nothing to review.
	_, err = f.db.ExecContext(t.Context(), `UPDATE worker_result_dispositions SET change_state = 'rejected', change_operation_id = 'reject-1', changed_at = ? WHERE result_id = 'result-job-1'`, timelayout.Format(time.Now().UTC()))
	testutil.FailErr(t, "reject result", err)
	err = review("rejected", "result-job-1", nil)
	wantReject(t, err, policycode.ReviewOfNotAdmitted.String())
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Data["merge_status"] != "rejected" || reject.Data["worker"] != "surveyor" {
		t.Fatalf("refusal data = %+v", reject)
	}
}

func TestLookupByResultResolvesSettledRoundJob(t *testing.T) {
	f := newWorkerToolsFixture(t)
	f.deliver(t, "job-1")
	resHandle := "result-job-1"

	var nilReads *TaskReads
	if got, ok := nilReads.LookupByResult(t.Context(), resHandle); ok || got != nil {
		t.Fatalf("nil reads LookupByResult = (%+v, %v), want (nil, false)", got, ok)
	}
	if got, ok := f.queue.reads.LookupByResult(t.Context(), "res-missing"); ok || got != nil {
		t.Fatalf("missing handle LookupByResult = (%+v, %v), want (nil, false)", got, ok)
	}
	got, ok := f.queue.reads.LookupByResult(t.Context(), " "+resHandle+" ")
	if !ok || got == nil || got.ID != "job-1" {
		t.Fatalf("LookupByResult(%q) = (%+v, %v), want job-1", resHandle, got, ok)
	}
}

func startRunningRound(t *testing.T, f *workerToolsFixture, jobID string) {
	t.Helper()
	testutil.FailErr(t, "insert running job", f.queue.store.InsertTask(t.Context(), api.WorkerTask{
		ID: jobID, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
		AgentType: "repo-researcher", Status: api.WorkerStatusRunning, ExecutionTarget: api.ExecutionTargetLocal,
		Prompt: "survey", Brief: "survey",
	}))
	_, err := f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-" + jobID}, f.workerID, workerrecords.RoundSpec{
		JobID: jobID, ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit running round", err)
}

func TestLatestRoundJobRequiresTheRecordedJob(t *testing.T) {
	f := newWorkerToolsFixture(t)
	ctx := t.Context()
	readErr := errors.New("unreadable job")
	var fail error
	var called string
	read := func(_ context.Context, id string) (*api.WorkerTask, bool, error) {
		called = id
		return nil, false, fail
	}
	latest := func() (*api.WorkerTask, error) {
		t.Helper()
		w, err := f.records.Worker(ctx, f.coord, f.workerID)
		testutil.FailErr(t, "read worker", err)
		return latestRoundJob(ctx, f.records, f.coord, w, read)
	}
	if job, err := latest(); job != nil || err != nil || called != "" {
		t.Fatalf("before the first round: job %+v, error %v, read %q", job, err, called)
	}
	f.deliver(t, "job-1")
	if job, err := latest(); job != nil || err == nil || called != "job-1" {
		t.Fatalf("missing job: job %+v, error %v, read %q", job, err, called)
	}
	fail = readErr
	if job, err := latest(); job != nil || !errors.Is(err, readErr) {
		t.Fatalf("failed read: job %+v, error %v", job, err)
	}
}
