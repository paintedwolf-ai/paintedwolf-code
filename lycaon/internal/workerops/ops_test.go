package workerops_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeradmission/admissiontest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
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

type fixture struct {
	db       *db.Store
	records  *workerrecords.Store
	jobs     jobs
	dec      decisions
	svc      *workerops.Service
	coord    workerrecords.Actor
	workerID string
	// recorded are the recorded instructions by operation, and enqueued the
	// ones that started a round.
	recorded       map[string]recordedInstruction
	enqueued       []workerops.InstructionPlan
	passes         int
	observedRounds map[string]int64
}

func now() string { return timelayout.Format(time.Now().UTC()) }

func newFixture(t *testing.T) *fixture {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "ops.db")
	testdbseed.InsertSession(t, sqlDB, "coord", testdbseed.DefaultProjectID)
	_, err := sqlDB.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('child', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'repo-researcher', ?, ?, ?, 'coord', NULL)`, testdbseed.DefaultProjectID, now(), now(), now())
	testutil.FailErr(t, "insert child", err)
	records := workerrecords.New(sqlDB)
	f := &fixture{db: sqlDB, records: records, jobs: jobs{}, dec: decisions{}, recorded: map[string]recordedInstruction{},
		coord: workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}}
	f.svc = &workerops.Service{Coordination: admissiontest.Allow(),
		Reader: workerops.Reader{Records: records, Jobs: f.jobs, Decisions: f.dec},
		ResumeReadyWaits: func(context.Context) (int, error) {
			f.passes++
			return 0, nil
		},
		Agents: func(agent string) (bool, bool) {
			switch agent {
			case "implementer":
				return true, true
			case "repo-researcher":
				return false, true
			}
			return false, false
		},
	}
	w, err := records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{Name: "surveyor", AgentType: "repo-researcher", ScopeMode: "read", ChildSessionID: "child"})
	testutil.FailErr(t, "create worker", err)
	f.workerID = w.WorkerID
	return f
}

func (f *fixture) job(t *testing.T, id string, status api.WorkerStatus, legStatus string) {
	t.Helper()
	_, err := f.db.ExecContext(t.Context(), `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, hold_reason, prompt, brief, created_at)
		VALUES (?1, ?2, 'coord', 'child', 'repo-researcher', ?3, iif(?3 = 'held', 'decision', ''), 'p', 'b', ?4)`, id, testdbseed.DefaultProjectID, string(status), now())
	testutil.FailErr(t, "insert job "+id, err)
	task := &api.WorkerTask{ID: id, Status: status}
	if status == api.WorkerStatusHeld {
		task.HoldReason = string(workerstate.HeldForDecision)
	}
	if legStatus != "" {
		task.Result = &api.WorkerResult{CompletionReport: &api.WorkerCompletionReport{LegStatus: api.CompletionLegStatus(legStatus)}}
	}
	f.jobs[id] = task
}

// waitingJob adds a job whose producer has no ready output.
func (f *fixture) waitingJob(t *testing.T, id string) {
	t.Helper()
	f.job(t, id, api.WorkerStatusPending, "")
	f.jobs[id].AfterWorkers = []string{"producer"}
}

// round runs one round on jobID to settlement, with a result and optional
// checkpoint.
func (f *fixture) round(t *testing.T, jobID, legStatus, checkpoint string) {
	t.Helper()
	f.job(t, jobID, api.WorkerStatusRunning, "")
	_, err := f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-" + jobID}, f.workerID, workerrecords.RoundSpec{JobID: jobID, ExecutionTarget: "local"})
	testutil.FailErr(t, "admit", err)
	f.settle(t, jobID, legStatus, checkpoint)
}

func (f *fixture) settle(t *testing.T, jobID, legStatus, checkpoint string) {
	t.Helper()
	_, err := f.db.ExecContext(t.Context(), `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', ?)`, "result-"+jobID, jobID, now())
	testutil.FailErr(t, "insert result", err)
	n, err := db.New(f.db).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{
		SettledAt: db.NullString(now()), CheckpointID: checkpoint, JobID: jobID,
	})
	testutil.FailErr(t, "settle", err)
	if n != 1 {
		t.Fatalf("settle %s touched %d rounds", jobID, n)
	}
	status := api.WorkerStatusComplete
	if legStatus == "" {
		status = api.WorkerStatusFailed
	}
	f.jobs[jobID] = &api.WorkerTask{ID: jobID, Status: status}
	if legStatus != "" {
		f.jobs[jobID].Result = &api.WorkerResult{CompletionReport: &api.WorkerCompletionReport{LegStatus: api.CompletionLegStatus(legStatus)}}
	}
}

// roundJob gives the job of the round that a planned instruction starts.
type roundJob func(workerops.InstructionPlan) *workerops.RoundJob

// record carries out a planned instruction as the commit of its row does. A
// commit whose outcome was lost carries out the same plan again.
func record(ctx context.Context, database *db.Store, svc *workerops.Service, actor workerrecords.Actor, operation workerrecords.Op, plan workerops.InstructionPlan, job roundJob) (workerops.Receipt, error) {
	defer svc.HoldWorkers(plan.WorkerID)()
	var round *workerops.RoundJob
	if plan.Starts && job != nil {
		round = job(plan)
	}
	var receipt workerops.Receipt
	err := db.InTx(ctx, database, db.New(database), nil, func(_ *db.Queries, tx *sql.Tx) error {
		var err error
		receipt, err = svc.InstructTx(ctx, tx, actor, operation, "message-"+operation.ID, plan, round, false)
		return err
	})
	if err != nil {
		return workerops.Receipt{}, err
	}
	svc.Instructed(ctx, receipt)
	return receipt, nil
}

// seen is the same observation of every worker.
func seen(check workerops.RoundCheck, round int64) func(string) (workerops.RoundCheck, int64) {
	return func(string) (workerops.RoundCheck, int64) { return check, round }
}

func onRound(round int64) func(string) (workerops.RoundCheck, int64) {
	return seen(workerops.RoundCheckExact, round)
}

// enqueue gives the round the job next, in the chat and with the agent of its worker.
func (f *fixture) enqueue(next string) roundJob {
	return func(plan workerops.InstructionPlan) *workerops.RoundJob {
		return &workerops.RoundJob{ID: next, ExecutionTarget: "local", Insert: func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
				SELECT ?, ?, session_id, child_session_id, coalesce(nullif(?, ''), agent_type), 'pending', 'p', 'b', ? FROM workers WHERE id = ?`,
				next, testdbseed.DefaultProjectID, plan.AgentType, now(), plan.WorkerID)
			return err
		}}
	}
}

func (f *fixture) state(t *testing.T) workerstate.View {
	t.Helper()
	w, err := f.records.Worker(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "worker", err)
	snap, err := f.svc.Reader.Read(t.Context(), f.coord, w)
	testutil.FailErr(t, "read", err)
	return snap.View
}

// observed is the roster that a turn starting now is compiled with.
func (f *fixture) observed(t *testing.T) func(string) (workerops.RoundCheck, int64) {
	t.Helper()
	rounds := f.observedRounds
	if rounds == nil {
		aff, err := f.svc.Reader.SessionAffordances(t.Context(), f.coord)
		testutil.FailErr(t, "observe worker roster", err)
		rounds = aff.ObservedRounds
	}
	return func(worker string) (workerops.RoundCheck, int64) {
		if round, ok := rounds[worker]; ok {
			return workerops.RoundCheckExact, round
		}
		return workerops.RoundCheckAbsent, 0
	}
}

// instruct plans an instruction and records it. An instruction that names no
// observation is given by a turn that sees the workers as they are.
func (f *fixture) instruct(t *testing.T, opID string, in workerops.Instruction, job roundJob) (workerops.Receipt, error) {
	t.Helper()
	if in.Observed == nil {
		in.Observed = f.observed(t)
	}
	plan, _, err := f.svc.PlanInstruction(t.Context(), f.coord, in)
	if err != nil {
		return workerops.Receipt{}, err
	}
	return f.record(t, opID, plan, job)
}

func (f *fixture) record(t *testing.T, opID string, plan workerops.InstructionPlan, job roundJob) (workerops.Receipt, error) {
	t.Helper()
	receipt, err := record(t.Context(), f.db, f.svc, f.coord, op(opID), plan, job)
	if err != nil {
		return receipt, err
	}
	if _, known := f.recorded[opID]; !known {
		f.recorded[opID] = recordedInstruction{plan: plan, job: job}
	}
	if receipt.Outcome == recordrelations.InstructStarted && f.jobs[receipt.JobID] == nil {
		f.enqueued = append(f.enqueued, plan)
		f.jobs[receipt.JobID] = &api.WorkerTask{ID: receipt.JobID, Status: api.WorkerStatusPending, ChildSessionID: receipt.ChildSessionID, AgentType: receipt.AgentType}
	}
	return receipt, nil
}

// recordedInstruction is what the commit of an instruction keeps: its plan and
// the job of the round that it starts.
type recordedInstruction struct {
	plan workerops.InstructionPlan
	job  roundJob
}

// again carries out a recorded instruction once more, as its commit kept it.
func (f *fixture) again(t *testing.T, opID string) (workerops.Receipt, error) {
	t.Helper()
	kept := f.recorded[opID]
	return f.record(t, opID, kept.plan, kept.job)
}

// stop records a stop and ends the stopped round as its commit does.
func (f *fixture) stop(t *testing.T, opID, workerID, reason string, end func(jobID string)) (workerops.Stop, error) {
	t.Helper()
	var stop workerops.Stop
	err := db.InTx(t.Context(), f.db, db.New(f.db), nil, func(_ *db.Queries, tx *sql.Tx) error {
		var err error
		stop, err = f.svc.StopTx(t.Context(), tx, f.coord, op(opID), workerID, reason)
		return err
	})
	if err == nil && stop.JobID != "" {
		end(stop.JobID)
	}
	return stop, err
}

func op(id string) workerrecords.Op { return workerrecords.Op{ID: id} }

// A surveyor that delivered becomes the implementer with one instruction:
// the same conversation, a new round, its result accounted for.
func TestInstructStartsARoundAndAccountsForTheResult(t *testing.T) {
	f := newFixture(t)
	f.round(t, "job-1", "complete", "")
	if v := f.state(t); v.State != api.WorkerStateDelivered || v.Reason != workerstate.ReasonUnaccounted {
		t.Fatalf("before = %+v", v)
	}
	receipt, err := f.instruct(t, "instruct-1", workerops.Instruction{
		Worker: "surveyor", Instructions: "implement the fix you found", AgentType: "implementer", Goal: "Fix the parser",
	}, f.enqueue("job-2"))
	testutil.FailErr(t, "instruct", err)
	if receipt.Outcome != recordrelations.InstructStarted || receipt.Round != 2 || receipt.JobID != "job-2" || receipt.Accounted != "result-job-1" {
		t.Fatalf("receipt = %+v", receipt)
	}
	if len(f.enqueued) != 1 || f.enqueued[0].ScopeMode != "write" || f.enqueued[0].AgentType != "implementer" {
		t.Fatalf("enqueued = %+v", f.enqueued)
	}
	w, err := f.records.Worker(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "worker", err)
	if w.AgentType != "implementer" || w.ScopeMode != "write" || w.Charter.Goal != "Fix the parser" || w.ChildSessionID != "child" {
		t.Fatalf("worker = %+v", w)
	}
	if v := f.state(t); v.State != api.WorkerStateWorking || v.Reason != workerstate.ReasonQueued {
		t.Fatalf("after = %+v", v)
	}
}

// An instruction to a running round is queued for its next model call and
// starts nothing.
func TestInstructQueuesForARunningRound(t *testing.T) {
	f := newFixture(t)
	f.job(t, "job-1", api.WorkerStatusRunning, "")
	_, err := f.records.AdmitRound(t.Context(), f.coord, op("admit"), f.workerID, workerrecords.RoundSpec{JobID: "job-1", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit", err)
	receipt, err := f.instruct(t, "instruct", workerops.Instruction{Worker: "surveyor", Instructions: "also read the encoder"}, f.enqueue("unused"))
	testutil.FailErr(t, "instruct", err)
	if receipt.Outcome != recordrelations.InstructQueued || receipt.Round != 1 || len(f.enqueued) != 0 {
		t.Fatalf("receipt = %+v enqueued = %d", receipt, len(f.enqueued))
	}
	// An agent change waits for the round to end.
	_, err = f.instruct(t, "change", workerops.Instruction{Worker: "surveyor", Instructions: "implement", AgentType: "implementer"}, f.enqueue("unused"))
	var refusal *workerops.Refusal
	if !errors.As(err, &refusal) || refusal.AgentChange != workerstate.AgentChangeBusy {
		t.Fatalf("err = %v", err)
	}
}

// The worker can park between the state an instruction reads and the moment it
// is stored, so every queued instruction asks for the wake.
func TestEveryQueuedInstructionAsksForTheWake(t *testing.T) {
	for _, status := range []api.WorkerStatus{api.WorkerStatusRunning, api.WorkerStatusWaiting} {
		t.Run(string(status), func(t *testing.T) {
			f := newFixture(t)
			f.job(t, "job-1", status, "")
			_, err := f.records.AdmitRound(t.Context(), f.coord, op("admit"), f.workerID, workerrecords.RoundSpec{JobID: "job-1", ExecutionTarget: "local"})
			testutil.FailErr(t, "admit", err)
			receipt, err := f.instruct(t, "send", workerops.Instruction{Worker: "surveyor", Instructions: "the server is up now"}, f.enqueue("unused"))
			testutil.FailErr(t, "instruct", err)
			if receipt.Outcome != recordrelations.InstructQueued || receipt.JobID != "job-1" || f.passes != 1 {
				t.Fatalf("receipt = %+v passes = %d", receipt, f.passes)
			}
		})
	}
}

func TestInstructRefusalsFollowState(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*testing.T, *fixture)
		state api.WorkerState
	}{
		{"asking", func(t *testing.T, f *fixture) {
			f.job(t, "job-1", api.WorkerStatusRunning, "")
			_, err := f.records.AdmitRound(t.Context(), f.coord, op("admit"), f.workerID, workerrecords.RoundSpec{JobID: "job-1", ExecutionTarget: "local"})
			testutil.FailErr(t, "admit", err)
			f.dec["child"] = api.WorkerDecisionRequest{ChildSessionID: "child", WorkerID: "job-1", Question: "which?"}
		}, api.WorkerStateAsking},
		{"waiting", func(t *testing.T, f *fixture) {
			f.waitingJob(t, "job-1")
			_, err := f.records.AdmitRound(t.Context(), f.coord, op("admit"), f.workerID, workerrecords.RoundSpec{JobID: "job-1", ExecutionTarget: "local"})
			testutil.FailErr(t, "admit", err)
		}, api.WorkerStateWaiting},
		{"closed", func(t *testing.T, f *fixture) {
			_, err := f.records.Close(t.Context(), f.coord, op("close"), f.workerID, "withdrawn")
			testutil.FailErr(t, "close", err)
		}, api.WorkerStateClosed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			tc.setup(t, f)
			_, err := f.instruct(t, "instruct", workerops.Instruction{Worker: "surveyor", Instructions: "go"}, f.enqueue("job-x"))
			var refusal *workerops.Refusal
			if tc.state == api.WorkerStateClosed {
				// A closed worker no longer resolves by name for new work.
				if refusal == nil && err == nil {
					t.Fatal("closed worker instructed")
				}
				return
			}
			if !errors.As(err, &refusal) || refusal.View.State != tc.state || len(f.enqueued) != 0 {
				t.Fatalf("err = %v enqueued = %d", err, len(f.enqueued))
			}
		})
	}
}

// A write worker cannot become a read worker while its changes are open,
// shelved ones included.
func TestAgentChangeRefusedWithOpenChanges(t *testing.T) {
	f := newFixture(t)
	f.round(t, "job-1", "complete", "")
	_, err := f.instruct(t, "to-write", workerops.Instruction{Worker: "surveyor", Instructions: "implement", AgentType: "implementer"}, f.enqueue("job-2"))
	testutil.FailErr(t, "to write", err)
	f.settle(t, "job-2", "complete", "checkpoint-2")
	d, err := f.svc.Shelve(t.Context(), f.coord, op("shelve"), "result-job-2", "waiting on the API freeze")
	testutil.FailErr(t, "shelve", err)
	if d.ChangeState != workerrecords.ChangeShelved || d.AccountedAt == "" {
		t.Fatalf("disposition = %+v", d)
	}
	if v := f.state(t); v.State != api.WorkerStateIdle || !v.Admits(workerstate.OpPromote) || v.Admits(workerstate.OpShelve) {
		t.Fatalf("after shelving = %+v", v)
	}
	_, err = f.instruct(t, "to-read", workerops.Instruction{Worker: "surveyor", Instructions: "survey", AgentType: "repo-researcher"}, f.enqueue("job-3"))
	var refusal *workerops.Refusal
	if !errors.As(err, &refusal) || refusal.AgentChange != workerstate.AgentChangeOpenChanges {
		t.Fatalf("err = %v", err)
	}
}

// Shelving names one result; a result that changed nothing has nothing to
// shelve even while a later one does.
func TestShelveNeedsChanges(t *testing.T) {
	f := newFixture(t)
	f.round(t, "job-1", "complete", "")
	_, err := f.svc.Shelve(t.Context(), f.coord, op("shelve-none"), "result-job-1", "later")
	var refusal *workerops.Refusal
	if !errors.As(err, &refusal) || refusal.View.State != api.WorkerStateDelivered {
		t.Fatalf("shelving with nothing open: err = %v", err)
	}
	_, err = f.instruct(t, "to-write", workerops.Instruction{Worker: "surveyor", Instructions: "implement", AgentType: "implementer"}, f.enqueue("job-2"))
	testutil.FailErr(t, "to write", err)
	f.settle(t, "job-2", "complete", "checkpoint-2")
	_, err = f.svc.Shelve(t.Context(), f.coord, op("shelve-1"), "result-job-1", "later")
	if !errors.Is(err, workerops.ErrNoChanges) {
		t.Fatalf("err = %v, want no changes", err)
	}
	_, err = f.svc.Shelve(t.Context(), f.coord, op("shelve-2"), "result-job-2", " ")
	if !errors.Is(err, workerrecords.ErrReasonRequired) {
		t.Fatalf("err = %v", err)
	}
}

// History pages older messages and resolves nothing.
func TestHistoryPagesWithoutResolving(t *testing.T) {
	f := newFixture(t)
	f.job(t, "job-1", api.WorkerStatusRunning, "")
	_, err := f.records.AdmitRound(t.Context(), f.coord, op("admit"), f.workerID, workerrecords.RoundSpec{JobID: "job-1", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit", err)
	for i := range 5 {
		_, err := f.records.AppendMessage(t.Context(), f.coord, op("m"+string(rune('a'+i))), f.workerID, workerrecords.MessageSpec{Body: "note"})
		testutil.FailErr(t, "append", err)
	}
	page, err := f.svc.HistoryPaged(t.Context(), f.coord, "surveyor", workerops.HistoryQuery{BeforeSeq: 0, Limit: 3})
	testutil.FailErr(t, "history", err)
	if len(page.Messages) != 3 || page.Messages[0].Seq != 5 || page.Before != 3 || len(page.Rounds) != 1 {
		t.Fatalf("page = %+v", page)
	}
	older, err := f.svc.HistoryPaged(t.Context(), f.coord, "surveyor", workerops.HistoryQuery{BeforeSeq: page.Before, Limit: 3})
	testutil.FailErr(t, "older", err)
	if len(older.Messages) != 2 || older.Before != 0 {
		t.Fatalf("older = %+v", older)
	}
}

// An instruction carried out again returns what it did the first time, though
// the worker is now working on the round it started.
func TestInstructReplaysItsFirstReceipt(t *testing.T) {
	f := newFixture(t)
	f.round(t, "job-1", "complete", "")
	first, err := f.instruct(t, "instruct", workerops.Instruction{Worker: "surveyor", Instructions: "look again", Observed: onRound(1)}, f.enqueue("job-2"))
	testutil.FailErr(t, "instruct", err)
	again, err := f.again(t, "instruct")
	testutil.FailErr(t, "replay", err)
	if again != first || len(f.enqueued) != 1 {
		t.Fatalf("replay = %+v, first = %+v, enqueued %d", again, first, len(f.enqueued))
	}
	queued, err := f.instruct(t, "queue", workerops.Instruction{Worker: "surveyor", Instructions: "and the caller"}, nil)
	testutil.FailErr(t, "queue", err)
	replayed, err := f.again(t, "queue")
	testutil.FailErr(t, "replay queued", err)
	if replayed != queued || queued.JobID != "job-2" {
		t.Fatalf("queued = %+v, replayed = %+v", queued, replayed)
	}
	for id, body := range map[string]string{"instruct": "look again", "queue": "and the caller"} {
		for _, changed := range []workerops.Instruction{
			{Worker: "surveyor", Instructions: "different"},
			{Worker: "surveyor", Instructions: body, Goal: "another goal"},
		} {
			if _, err := f.instruct(t, id, changed, nil); !errors.Is(err, workerrecords.ErrOperationConflict) {
				t.Fatalf("changed %s replay %+v: %v", id, changed, err)
			}
		}
	}
	// The first call may have stopped before it asked.
	if f.passes != 2 {
		t.Fatalf("passes = %d", f.passes)
	}
}

// A worker name resolves to the job of its latest result, and delivered
// workers are counted; a name with no worker, or no result yet, resolves to
// nothing.
func TestLatestResultJobAndDeliveredCount(t *testing.T) {
	f := newFixture(t)
	if _, ok, err := f.svc.Reader.LatestResultJob(t.Context(), f.coord, "surveyor"); ok || err != nil {
		t.Fatalf("before any result: ok=%v err=%v", ok, err)
	}
	if n, err := f.svc.Reader.CountState(t.Context(), f.coord, api.WorkerStateDelivered); n != 0 || err != nil {
		t.Fatalf("delivered before any result = %d, %v", n, err)
	}
	f.round(t, "job-1", "complete", "")
	job, ok, err := f.svc.Reader.LatestResultJob(t.Context(), f.coord, "surveyor")
	if !ok || err != nil || job != "job-1" {
		t.Fatalf("latest result job = %q ok=%v err=%v", job, ok, err)
	}
	if n, err := f.svc.Reader.CountState(t.Context(), f.coord, api.WorkerStateDelivered); n != 1 || err != nil {
		t.Fatalf("delivered = %d, %v", n, err)
	}
	if _, ok, err := f.svc.Reader.LatestResultJob(t.Context(), f.coord, "nobody"); ok || err != nil {
		t.Fatalf("unknown name: ok=%v err=%v", ok, err)
	}
}

// A held round says what it waits for: the pause of its run, the answer to its
// question, or nothing more once its round is recorded.
func TestHeldRoundSaysWhatItWaitsFor(t *testing.T) {
	for reason, want := range map[workerstate.HoldReason]struct {
		state  api.WorkerState
		reason workerstate.Reason
	}{
		workerstate.HeldByPause:     {api.WorkerStateWaiting, workerstate.ReasonRunPaused},
		workerstate.HeldForDecision: {api.WorkerStateAsking, workerstate.ReasonNone},
	} {
		t.Run(string(reason), func(t *testing.T) {
			f := newFixture(t)
			f.job(t, "job-1", api.WorkerStatusHeld, "")
			f.jobs["job-1"].HoldReason = string(reason)
			_, err := f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit"}, f.workerID, workerrecords.RoundSpec{JobID: "job-1", ExecutionTarget: "local"})
			testutil.FailErr(t, "admit", err)
			if v := f.state(t); v.State != want.state || v.Reason != want.reason {
				t.Fatalf("held worker = %+v, want %s %q", v, want.state, want.reason)
			}
		})
	}
}

// Deleting a worker's chat closes the worker, and its state says why.
func TestLostChildSessionMakesTheWorkerUnusable(t *testing.T) {
	f := newFixture(t)
	f.round(t, "job-1", "complete", "")
	if v := f.state(t); v.Reason == workerstate.ReasonSessionUnusable {
		t.Fatalf("a worker with its session was unusable: %+v", v)
	}
	f.deleteChat(t)
	if v := f.state(t); v.State != api.WorkerStateClosed || v.Reason != workerstate.ReasonSessionUnusable {
		t.Fatalf("after losing the child session: %+v", v)
	}
}

// A round can end before its chat exists. Its worker cannot be instructed.
func TestASettledRoundWithoutAChatMakesTheWorkerUnusable(t *testing.T) {
	f := newFixture(t)
	f.round(t, "job-1", "complete", "")
	_, err := f.db.ExecContext(t.Context(), `UPDATE workers SET child_session_id = NULL WHERE id = ?`, f.workerID)
	testutil.FailErr(t, "remove the chat", err)
	if v := f.state(t); v.State != api.WorkerStateClosed || v.Reason != workerstate.ReasonSessionUnusable {
		t.Fatalf("worker without a chat = %+v", v)
	}
}

func (f *fixture) deleteChat(t *testing.T) {
	t.Helper()
	testutil.FailErr(t, "delete the worker's chat", store.NewSQL(f.db).Sessions.Delete(t.Context(), "child"))
}

// settleStop settles a stopped round as the job queue does, with what the stop withdraws.
func (f *fixture) settleStop(t *testing.T, jobID string) {
	t.Helper()
	q := db.New(f.db)
	_, err := q.SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{SettledAt: db.NullString(now()), JobID: jobID})
	testutil.FailErr(t, "settle round", err)
	stop, err := workerrecords.ReadJobStop(t.Context(), q, jobID)
	testutil.FailErr(t, "read stop", err)
	row, err := q.GetWorker(t.Context(), f.workerID)
	testutil.FailErr(t, "read worker", err)
	withdrawal, err := stop.Withdrawal(t.Context(), q, row, jobID)
	testutil.FailErr(t, "read withdrawal", err)
	testutil.FailErr(t, "finish withdrawal", withdrawal.Settle(t.Context(), q, now()))
}

// A pending round whose producer has not delivered waits on its
// prerequisite and queues once the producer's output is ready; withdrawing
// the waiting worker cancels that round first, so the worker can close.
func TestWaitingOnAPrerequisiteAndWithdrawal(t *testing.T) {
	f := newFixture(t)
	f.job(t, "job-1", api.WorkerStatusPending, "")
	f.jobs["job-1"].AfterWorkers = []string{"producer-job"}
	f.jobs["job-1"].Dependencies = []api.WorkerDependency{{WorkerID: "producer-job", State: api.WorkerDependencyStateWaiting}}
	_, err := f.records.AdmitRound(t.Context(), f.coord, op("admit"), f.workerID, workerrecords.RoundSpec{JobID: "job-1", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit", err)
	if v := f.state(t); v.State != api.WorkerStateWaiting {
		t.Fatalf("before the producer delivers: %+v", v)
	}
	f.jobs["job-1"].Dependencies[0].State = api.WorkerDependencyStateReady
	if v := f.state(t); v.State != api.WorkerStateWorking || v.Reason != workerstate.ReasonQueued {
		t.Fatalf("once the producer delivered: %+v", v)
	}
	f.jobs["job-1"].Dependencies[0].State = api.WorkerDependencyStateUnreadable
	var cancelled []string
	stop, err := f.stop(t, "withdraw", f.workerID, "", func(jobID string) {
		cancelled = append(cancelled, jobID)
		f.settleStop(t, jobID)
	})
	testutil.FailErr(t, "withdraw", err)
	if !stop.Withdrawn || len(cancelled) != 1 || cancelled[0] != "job-1" {
		t.Fatalf("stop = %+v cancelled = %v", stop, cancelled)
	}
	if v := f.state(t); v.State != api.WorkerStateClosed {
		t.Fatalf("after withdrawal: %+v", v)
	}
}

// unreadJob is a store in which one job cannot be read.
type unreadJob struct {
	jobs
	id string
}

func (j unreadJob) Get(id string) (*api.WorkerTask, bool) {
	if id == j.id {
		return nil, false
	}
	return j.jobs.Get(id)
}

func (j unreadJob) ReadTask(ctx context.Context, id string) (*api.WorkerTask, bool, error) {
	if id == j.id {
		return nil, false, errors.New("job unreadable")
	}
	return j.jobs.ReadTask(ctx, id)
}

// Reading the dependent captures its prerequisites. Another lookup could
// observe a different producer round.
func TestRoundUsesOnlyTheDependentObservation(t *testing.T) {
	f := newFixture(t)
	f.job(t, "job-1", api.WorkerStatusPending, "")
	f.jobs["job-1"].AfterWorkers = []string{"producer-job"}
	f.jobs["job-1"].Dependencies = []api.WorkerDependency{{WorkerID: "producer-job", State: api.WorkerDependencyStateReady}}
	_, err := f.records.AdmitRound(t.Context(), f.coord, op("admit"), f.workerID, workerrecords.RoundSpec{JobID: "job-1", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit", err)
	w, err := f.records.Worker(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "worker", err)
	reader := f.svc.Reader
	reader.Jobs = unreadJob{jobs: f.jobs, id: "job-1"}
	if snap, err := reader.Read(t.Context(), f.coord, w); err == nil {
		t.Fatalf("with dependent unread the worker is %+v", snap.View)
	}
	reader.Jobs = unreadJob{jobs: f.jobs, id: "producer-job"}
	snap, err := reader.Read(t.Context(), f.coord, w)
	testutil.FailErr(t, "read observed dependency", err)
	if v := snap.View; v.State != api.WorkerStateWorking || v.Reason != workerstate.ReasonQueued {
		t.Fatalf("with an observed ready producer: %+v", v)
	}
	f.jobs["job-1"].Dependencies[0].State = api.WorkerDependencyStateUnreadable
	snap, err = reader.Read(t.Context(), f.coord, w)
	testutil.FailErr(t, "read damaged dependency", err)
	if v := snap.View; v.State != api.WorkerStateWaiting || v.Reason != workerstate.ReasonPrerequisite {
		t.Fatalf("with a damaged producer: %+v", v)
	}
}

// Two concurrent instructions observing the same idle round start one round;
// the second is rejected as stale rather than queuing onto an unobserved round.
func TestConcurrentInstructionsStartOneRound(t *testing.T) {
	f := newFixture(t)
	f.round(t, "job-1", "complete", "")
	var wg sync.WaitGroup
	receipts := make([]workerops.Receipt, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Go(func() {
			plan, _, err := f.svc.PlanInstruction(t.Context(), f.coord, workerops.Instruction{
				Worker: "surveyor", Instructions: "look again " + strconv.Itoa(i), Observed: onRound(1),
			})
			if err != nil {
				errs[i] = err
				return
			}
			receipts[i], errs[i] = record(t.Context(), f.db, f.svc, f.coord, op("concurrent-"+strconv.Itoa(i)), plan, f.enqueue("next-"+strconv.Itoa(i)))
		})
	}
	wg.Wait()
	started, stale := 0, 0
	for i := range 2 {
		if errs[i] == nil {
			if receipts[i].Outcome == recordrelations.InstructStarted {
				started++
			}
			continue
		}
		var staleErr *workerops.StaleRoundError
		if errors.As(errs[i], &staleErr) && staleErr.Reason == workerops.StaleRoundChanged && staleErr.ExpectedRound == 1 && staleErr.ActualRound == 2 {
			stale++
			continue
		}
		t.Fatalf("instruct %d unexpected err: %v", i, errs[i])
	}
	var jobs int
	testutil.FailErr(t, "count jobs", f.db.QueryRowContext(t.Context(), `SELECT count(*) FROM worker_jobs WHERE id LIKE 'next-%'`).Scan(&jobs))
	if started != 1 || stale != 1 || jobs != 1 {
		t.Fatalf("started=%d stale=%d jobs=%d, want 1/1/1", started, stale, jobs)
	}
}

func TestShelveReplaysItsFirstDisposition(t *testing.T) {
	f := newFixture(t)
	f.round(t, "job-1", "complete", "checkpoint-1")
	first, err := f.svc.Shelve(t.Context(), f.coord, op("shelve-op"), "result-job-1", "defer until migration")
	testutil.FailErr(t, "shelve", err)
	again, err := f.svc.Shelve(t.Context(), f.coord, op("shelve-op"), "result-job-1", "defer until migration")
	testutil.FailErr(t, "replay shelve", err)
	if !reflect.DeepEqual(again, first) {
		t.Fatalf("replay = %+v, want %+v", again, first)
	}
	_, err = f.svc.Shelve(t.Context(), f.coord, op("shelve-op"), "result-job-1", "different reason")
	if !errors.Is(err, workerrecords.ErrOperationConflict) {
		t.Fatalf("conflicting shelve replay = %v, want ErrOperationConflict", err)
	}
}

func TestReadBoundedParityAndHistoryPagedBounds(t *testing.T) {
	f := newFixture(t)
	childActor := workerrecords.Actor{SessionID: "child", Role: workerrecords.RoleWorker, PrincipalID: "child"}
	for i := 1; i <= 44; i++ {
		jobID := fmt.Sprintf("job-%02d", i)
		if i == 1 {
			f.round(t, jobID, "complete", "")
		} else {
			_, err := f.instruct(t, fmt.Sprintf("start-%02d", i), workerops.Instruction{
				Worker: "surveyor", Instructions: fmt.Sprintf("round %d", i),
			}, f.enqueue(jobID))
			testutil.FailErr(t, "instruct round", err)
			f.settle(t, jobID, "complete", "")
		}
		if i < 44 {
			_, _ = f.records.AccountResult(t.Context(), f.coord, op(fmt.Sprintf("acct-%02d", i)), "result-"+jobID)
		}
	}

	w, err := f.records.Worker(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "worker", err)
	fullSnap, err := f.svc.Reader.Read(t.Context(), f.coord, w)
	testutil.FailErr(t, "full read", err)
	boundedSnap, err := f.svc.Reader.ReadBounded(t.Context(), f.coord, w, 4)
	testutil.FailErr(t, "bounded read", err)
	if !reflect.DeepEqual(boundedSnap.View, fullSnap.View) || len(boundedSnap.Rounds) != 4 {
		t.Fatalf("bounded view=%+v (rounds=%d), full=%+v", boundedSnap.View, len(boundedSnap.Rounds), fullSnap.View)
	}
	fullRes, _ := fullSnap.LatestResult()
	boundedRes, _ := boundedSnap.LatestResult()
	if boundedRes.ResultID != fullRes.ResultID {
		t.Fatalf("latest result bounded=%q full=%q", boundedRes.ResultID, fullRes.ResultID)
	}
	if gotJob, ok, err := f.svc.Reader.LatestResultJob(t.Context(), f.coord, "surveyor"); err != nil || !ok || gotJob != "job-44" {
		t.Fatalf("LatestResultJob = %q ok=%v err=%v", gotJob, ok, err)
	}
	if n, err := f.svc.Reader.CountState(t.Context(), f.coord, api.WorkerStateDelivered); err != nil || n != 1 {
		t.Fatalf("CountState delivered = %d err=%v", n, err)
	}

	// Start round 45 and send 60 messages including unread worker messages.
	_, err = f.instruct(t, "start-45", workerops.Instruction{
		Worker: "surveyor", Instructions: "round 45",
	}, f.enqueue("job-45"))
	testutil.FailErr(t, "start 45", err)
	for i := range 30 {
		_, err := f.records.AppendMessage(t.Context(), childActor, op(fmt.Sprintf("wmsg-%02d", i)), f.workerID, workerrecords.MessageSpec{
			Body: fmt.Sprintf("finding-%02d %s", i, strings.Repeat("m", 600)),
		})
		testutil.FailErr(t, "worker msg", err)
	}

	// Page all 45 rounds via BeforeRound.
	beforeRound := int64(0)
	totalRounds := 0
	for {
		page, err := f.svc.HistoryPaged(t.Context(), f.coord, "surveyor", workerops.HistoryQuery{BeforeRound: beforeRound})
		testutil.FailErr(t, "history paged rounds", err)
		if len(page.Rounds) > workerops.MaxHistoryRounds {
			t.Fatalf("round page len=%d > %d", len(page.Rounds), workerops.MaxHistoryRounds)
		}
		if len(page.Rounds) > 1 && page.Rounds[0].Ordinal >= page.Rounds[len(page.Rounds)-1].Ordinal {
			t.Fatalf("rounds within page not chronological: %d..%d", page.Rounds[0].Ordinal, page.Rounds[len(page.Rounds)-1].Ordinal)
		}
		totalRounds += len(page.Rounds)
		if page.BeforeRound == 0 {
			break
		}
		beforeRound = page.BeforeRound
	}
	if totalRounds != 45 {
		t.Fatalf("paged %d rounds, want 45", totalRounds)
	}

	// Page messages via Before and ensure unread coordinator page is still intact.
	p1, err := f.svc.HistoryPaged(t.Context(), f.coord, "surveyor", workerops.HistoryQuery{})
	testutil.FailErr(t, "history messages p1", err)
	if p1.Before == 0 || len(p1.Messages) == 0 {
		t.Fatalf("expected more message pages: len=%d before=%d", len(p1.Messages), p1.Before)
	}
	unread, err := f.records.Messages.ListOutstanding(t.Context(), f.coord, f.workerID, workerrecords.OutstandingOptions{Limit: 5, MaxBytes: workerrecords.MaxHistoryPageBytes})
	testutil.FailErr(t, "unread after history", err)
	if len(unread.Messages) != 5 {
		t.Fatalf("unread messages cleared by HistoryPaged: got %d", len(unread.Messages))
	}
}

// A run can end before the round transaction commits: the job must not stay behind.
func TestInstructCancelsTheJobOfARefusedRound(t *testing.T) {
	f := newFixture(t)
	f.round(t, "job-1", "complete", "")
	testdbseed.InsertWorkflowRun(t, f.db, "run-1", "coord", testdbseed.DefaultProjectID)
	_, err := f.instruct(t, "instruct-1", workerops.Instruction{Worker: "surveyor", Instructions: "go on"}, func(plan workerops.InstructionPlan) *workerops.RoundJob {
		job := f.enqueue("job-2")(plan)
		insert := job.Insert
		job.Insert = func(ctx context.Context, tx *sql.Tx) error {
			if err := insert(ctx, tx); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `UPDATE worker_jobs SET workflow_run_id = 'run-1' WHERE id = 'job-2'`)
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `UPDATE workflow_runs SET status = 'canceled', completed_at = updated_at WHERE id = 'run-1'`)
			return err
		}
		return job
	})
	if stopped, ok := runstate.IsNotRunnable(err); !ok || stopped.RunID != "run-1" {
		t.Fatalf("instruction for an ended run = %v, want it refused as ended", err)
	}
	var count int
	testutil.FailErr(t, "count job-2", f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM worker_jobs WHERE id = 'job-2'`).Scan(&count))
	if count != 0 {
		t.Fatalf("job-2 rows = %d, want 0 after rollback", count)
	}
}

// A plan that starts a round is not carried out without the round's job.
func TestInstructRefusesARoundWithoutAJob(t *testing.T) {
	f := newFixture(t)
	f.round(t, "job-1", "complete", "")
	_, err := f.instruct(t, "no-job", workerops.Instruction{Worker: "surveyor", Instructions: "continue work"}, nil)
	if !errors.Is(err, workerrecords.ErrJobBinding) {
		t.Fatalf("instruction without a job = %v, want ErrJobBinding", err)
	}
}

// Instructing a running worker with a new goal must update the charter and
// append the message in one transaction: if appending the message fails, the
// charter must remain unchanged.
func TestInstructRunningWorkerRefusedMessageRollsBackCharter(t *testing.T) {
	f := newFixture(t)
	_, err := f.records.SetCharter(t.Context(), f.coord, op("initial-brief"), f.workerID, api.WorkerTaskCharter{Goal: "original goal"})
	testutil.FailErr(t, "set initial charter", err)

	// Start round 1 so the worker is actively working.
	_, err = f.instruct(t, "start-1", workerops.Instruction{
		Worker: "surveyor", Instructions: "round 1",
	}, f.enqueue("job-1"))
	testutil.FailErr(t, "start round 1", err)

	// Refuse any message insert so AppendMessage fails after charter update would have run.
	_, err = f.db.ExecContext(t.Context(), `
		CREATE TRIGGER refuse_worker_message BEFORE INSERT ON worker_messages
		BEGIN
			SELECT RAISE(ABORT, 'message refused');
		END;
	`)
	testutil.FailErr(t, "install message trigger", err)

	_, err = f.instruct(t, "instruct-running-refused", workerops.Instruction{
		Worker: "surveyor", Instructions: "change course", Goal: "mutated goal",
	}, f.enqueue("unused-job"))
	if err == nil {
		t.Fatal("expected running-worker instruction to fail when message insert is refused")
	}

	reloaded, err := f.records.Worker(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "reload worker after refused message", err)
	if reloaded.Charter.Goal != "original goal" {
		t.Fatalf("charter goal = %q after refused message, want %q", reloaded.Charter.Goal, "original goal")
	}

	// Dropping the trigger lets a subsequent instruction atomically update both.
	_, err = f.db.ExecContext(t.Context(), `DROP TRIGGER refuse_worker_message`)
	testutil.FailErr(t, "drop message trigger", err)
	receipt, err := f.instruct(t, "instruct-running-ok", workerops.Instruction{
		Worker: "surveyor", Instructions: "change course", Goal: "updated goal",
	}, f.enqueue("unused-job"))
	testutil.FailErr(t, "instruct running worker after trigger removed", err)
	if receipt.Outcome != recordrelations.InstructQueued || receipt.InstructionSeq == 0 {
		t.Fatalf("receipt = %+v, want queued with non-zero seq", receipt)
	}
	reloaded, err = f.records.Worker(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "reload worker after ok instruction", err)
	if reloaded.Charter.Goal != "updated goal" {
		t.Fatalf("charter goal = %q after accepted instruction, want %q", reloaded.Charter.Goal, "updated goal")
	}
}

func TestInstructionRechecksBothProfilesButReplaysCommittedWork(t *testing.T) {
	for _, blocked := range []string{"coordinator", "worker"} {
		t.Run(blocked, func(t *testing.T) {
			f := newFixture(t)
			f.job(t, "job-1", api.WorkerStatusRunning, "")
			_, err := f.records.AdmitRound(t.Context(), f.coord, op("admit"), f.workerID, workerrecords.RoundSpec{JobID: "job-1", ExecutionTarget: "local"})
			testutil.FailErr(t, "admit", err)
			in := workerops.Instruction{Worker: "surveyor", Instructions: "read the encoder"}
			first, err := f.instruct(t, "first", in, f.enqueue("unused"))
			testutil.FailErr(t, "first", err)
			f.svc.Coordination.Allows = func(_ context.Context, session, profile string, _ bool) (bool, bool) {
				return profile != blocked, session == f.coord.SessionID
			}
			replay, err := f.again(t, "first")
			testutil.FailErr(t, "replay", err)
			if replay.Outcome != first.Outcome || replay.Round != first.Round {
				t.Fatalf("replay %+v, first %+v", replay, first)
			}
			in.Instructions = "read the decoder"
			_, err = f.instruct(t, "second", in, f.enqueue("unused"))
			reject := toolrejection.AsToolReject(err)
			if reject == nil || reject.Code != policycode.CoordinationRecordsProfileRequired || reject.Data["records_profile"] != blocked {
				t.Fatalf("wrong refusal for %s: %v", blocked, err)
			}
			f.svc.Coordination = admissiontest.Allow()
			in.Instructions = "read the parser"
			retry, err := f.instruct(t, "second", in, f.enqueue("unused"))
			testutil.FailErr(t, "send after restoring profile", err)
			if retry.Outcome != recordrelations.InstructQueued || len(f.enqueued) != 0 {
				t.Fatalf("retry %+v started %v", retry, f.enqueued)
			}
		})
	}
}
