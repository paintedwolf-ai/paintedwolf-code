package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/orchestration/orchestrationtest"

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
	"github.com/lycaon/lycaon/internal/testutil/recordtest"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/toolcontract"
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
	reg        *tools.DefaultRegistry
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
		decisions: sessiondecisions.NewSQL(database), reg: tools.NewDefaultRegistry(),
		coord: workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"},
		root:  t.TempDir(),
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
	testutil.FailErr(t, "register", RegisterWorkerTools(f.reg, WorkerToolDeps{Lanes: f.lanes, Ops: f.ops, Queue: f.queue, Tasks: f.queue.reads, Plan: plantest.New(t, plantest.Deps(f.records)), ComposePrompt: testComposePrompt}))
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

func (f *workerToolsFixture) run(t *testing.T, tool, call string, args map[string]any) (string, error) {
	t.Helper()
	out, _, err := f.runOut(t, tool, call, args)
	return out, err
}

func (f *workerToolsFixture) observedRoster(t *testing.T) tools.TurnWorkerRoster {
	t.Helper()
	aff, err := f.ops.Reader.SessionAffordances(t.Context(), f.coord, time.Time{})
	testutil.FailErr(t, "observe worker roster", err)
	return tools.TurnWorkerRoster{Known: true, Rounds: aff.ObservedRounds}
}

func (f *workerToolsFixture) runOut(t *testing.T, tool, call string, args map[string]any) (string, *tools.ToolInvocationOut, error) {
	t.Helper()
	effects := &tools.ToolInvocationOut{}
	out, err := f.reg.Run(t.Context(), tool, args, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "coord", ProjectID: testdbseed.DefaultProjectID, ToolCallID: call},
		Source:   tools.InvocationSource{ActiveRootID: "root-id", Roots: []projectroot.RootRef{{ID: "root-id", Path: f.root, IsPrimary: true}}},
		Turn:     tools.InvocationTurn{TurnWorkerRoster: f.observedRoster(t)},
		Effects:  tools.InvocationEffects{Out: effects},
	})
	return out, effects, err
}

// One instruction turns the delivered surveyor into the implementer on the
// same child session, and its result is where the new round completes; the
// model sees the worker, not the job. Replaying the call enqueues nothing new.
func TestInstructWorkerStartsTheNextRoundOnce(t *testing.T) {
	f := newWorkerToolsFixture(t)
	f.deliver(t, "job-1")
	args := map[string]any{"worker": "surveyor", "instructions": "implement the fix you found", "agent_type": "implementer"}
	out, effects, err := f.runOut(t, InstructWorkerTool, "call-1", args)
	testutil.FailErr(t, "instruct", err)
	var receipt map[string]any
	testutil.FailErr(t, "decode", json.Unmarshal([]byte(out), &receipt))
	if receipt["outcome"] != string(api.WorkerInstructOutcomeStarted) || receipt["round"] != float64(2) || receipt["accounted"] != "result-job-1" || receipt["job_id"] != nil {
		t.Fatalf("receipt = %s", out)
	}
	if effects.Dispatch == nil || effects.Dispatch.ChildSessionID != "child" || effects.Dispatch.AgentType != "implementer" {
		t.Fatalf("dispatch = %+v", effects.Dispatch)
	}
	if effects.Instruction == nil || effects.Instruction.Outcome != api.WorkerInstructOutcomeStarted || effects.Instruction.Round != 2 || effects.Instruction.InstructionSeq < 1 {
		t.Fatalf("instruction = %+v", effects.Instruction)
	}
	job, ok := f.queue.reads.Get(effects.Dispatch.WorkerID)
	if !ok || job.ChildSessionID != "child" || job.AgentType != "implementer" || job.EffectiveScope().Mode != api.TaskScopeModeWrite || job.Prompt != "implement the fix you found" {
		t.Fatalf("job = %+v", job)
	}
	again, err := f.run(t, InstructWorkerTool, "call-1", args)
	testutil.FailErr(t, "replay", err)
	if again != out {
		t.Fatalf("replay = %s, first = %s", again, out)
	}
	if n := countJobs(t, f.db); n != 2 {
		t.Fatalf("jobs = %d, want 2", n)
	}
}

func TestInstructWorkerWithNewBriefPassesUpdatedCharter(t *testing.T) {
	f := newWorkerToolsFixture(t)
	f.deliver(t, "job-1")
	var gotCharter api.WorkerTaskCharter
	var gotInstructions string
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register", RegisterWorkerTools(reg, WorkerToolDeps{
		Lanes: f.lanes,
		Ops:   f.ops, Queue: f.queue, Tasks: f.queue.reads, Plan: plantest.New(t, plantest.Deps(f.records)),
		ComposePrompt: func(_ context.Context, _ tools.ToolContext, _ string, brief api.WorkerTaskCharter, task *api.WorkerTask, _ *reviewcoverage.Binding) (string, error) {
			gotCharter = brief
			gotInstructions = task.Prompt
			return brief.Goal + "\n\n" + task.Prompt, nil
		},
	}))
	args := map[string]any{
		"worker":       "surveyor",
		"brief":        "Audit error handling paths",
		"instructions": "Start with parser.go",
	}
	_, err := reg.Run(t.Context(), InstructWorkerTool, args, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "coord", ProjectID: testdbseed.DefaultProjectID, ToolCallID: "call-brief-1"},
		Turn:     tools.InvocationTurn{TurnWorkerRoster: f.observedRoster(t)},
		Source:   tools.InvocationSource{ActiveRootID: "root-id", Roots: []projectroot.RootRef{{ID: "root-id", Path: f.root, IsPrimary: true}}},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	})
	testutil.FailErr(t, "instruct with brief", err)
	if gotCharter.Goal != "Audit error handling paths" || gotInstructions != "Start with parser.go" {
		t.Fatalf("got charter=%+v instructions=%q", gotCharter, gotInstructions)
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
	_, err := f.run(t, InstructWorkerTool, "call-1", map[string]any{"worker": "nobody", "instructions": "go"})
	wantReject(t, err, "WORKER_NAME_UNKNOWN")
	f.deliver(t, "job-1")
	_, err = f.run(t, InstructWorkerTool, "call-2", map[string]any{"worker": "surveyor", "instructions": "go", "agent_type": "no-such-agent"})
	wantReject(t, err, "WORKER_TYPE_UNAVAILABLE")
	_, err = f.run(t, ShelveOverlayTool, "call-3", map[string]any{"overlay_id": "result-job-1", "reason": "later"})
	wantReject(t, err, "RESULT_CHANGES_NOT_ADMITTED")
	var changeReject *toolrejection.ToolReject
	if !errors.As(err, &changeReject) || changeReject.Data["result_change"] != "none" || changeReject.Data["later_round_unsettled"] != false || changeReject.Data["promotion_in_flight"] != false {
		t.Fatalf("RESULT_CHANGES_NOT_ADMITTED data = %v, want result_change=none later_round_unsettled=false promotion_in_flight=false", changeReject.Data)
	}
	_, err = f.run(t, ShelveOverlayTool, "call-4", map[string]any{"overlay_id": "result-missing", "reason": "later"})
	wantReject(t, err, "RESULT_HANDLE_UNKNOWN")

	_, err = f.run(t, InstructWorkerTool, "call-5", map[string]any{"worker": "surveyor", "instructions": "keep going"})
	testutil.FailErr(t, "start round", err)
	job := latestJob(t, f.db)
	if _, putErr := f.decisions.Put(t.Context(), api.WorkerDecisionRequest{ChildSessionID: "child", WorkerID: job, Question: "which?"}); putErr != nil {
		testutil.FailErr(t, "put decision", putErr)
	}
	_, err = f.run(t, InstructWorkerTool, "call-6", map[string]any{"worker": "surveyor", "instructions": "also this"})
	wantReject(t, err, "INSTRUCT_WORKER_ASKING")
	// The card's next step answers the question it names.
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Data["worker"] != "surveyor" || reject.Data["job_id"] != nil {
		t.Fatalf("refusal data = %v, want the worker and no job", reject.Data)
	}
	// Oversized instruction to a working worker is refused with WORKER_MESSAGE_TOO_LARGE and stores nothing.
	testutil.FailErr(t, "end decision", db.New(f.db).DeleteWorkerDecisionByJob(t.Context(), job))
	_, err = f.run(t, InstructWorkerTool, "call-7", map[string]any{
		"worker":       "surveyor",
		"instructions": strings.Repeat("x", workerrecords.MaxMessageBodyBytes+1),
	})
	wantReject(t, err, "WORKER_MESSAGE_TOO_LARGE")
	var overReject *toolrejection.ToolReject
	if !errors.As(err, &overReject) || overReject.Data["rejection_field"] != "instructions" || overReject.Data["cap"] != workerrecords.MaxMessageBodyBytes {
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
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code.String() != code {
		t.Fatalf("err = %v, want %s", err, code)
	}
}

func TestWorkerHistoryReadsRoundsAndMessages(t *testing.T) {
	f := newWorkerToolsFixture(t)
	f.deliver(t, "job-1")
	_, err := f.run(t, InstructWorkerTool, "call-1", map[string]any{"worker": "surveyor", "instructions": "look at the encoder"})
	testutil.FailErr(t, "instruct", err)
	out, err := f.run(t, WorkerHistoryTool, "call-2", map[string]any{"worker": "surveyor"})
	testutil.FailErr(t, "history", err)
	var page struct {
		State    string           `json:"state"`
		Rounds   []map[string]any `json:"rounds"`
		Messages []map[string]any `json:"messages"`
	}
	testutil.FailErr(t, "decode", json.Unmarshal([]byte(out), &page))
	if page.State != "working" || len(page.Rounds) != 2 ||
		page.Rounds[0]["round"] != float64(1) || page.Rounds[0]["overlay_id"] != "result-job-1" ||
		page.Rounds[1]["round"] != float64(2) ||
		len(page.Messages) != 1 || page.Messages[0]["text"] != "look at the encoder" || page.Messages[0]["from"] != "coordinator" {
		t.Fatalf("history = %s", out)
	}
	// Only a settled round can say whether it changed anything.
	if changed := page.Rounds[0]["changed"]; changed != false {
		t.Fatalf("round 1 changed = %#v, want false", changed)
	}
	if changed, ok := page.Rounds[1]["changed"]; ok {
		t.Fatalf("running round 2 changed = %#v, want none", changed)
	}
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
			_, err := f.run(t, InstructWorkerTool, "call-1", map[string]any{"worker": "surveyor", "instructions": "check the encoder"})
			testutil.FailErr(t, "instruct", err)
			claimed, err := f.queue.ClaimNext(t.Context(), ClaimRequest{ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
			testutil.FailErr(t, "claim", err)
			if claimed == nil || claimed.ID != latestJob(t, f.db) {
				t.Fatalf("claimed %+v", claimed)
			}
			tc.end(t, f, claimed)
			out, err := f.run(t, WorkerHistoryTool, "call-2", map[string]any{"worker": "surveyor"})
			testutil.FailErr(t, "history", err)
			var page struct {
				State string `json:"state"`
			}
			testutil.FailErr(t, "decode", json.Unmarshal([]byte(out), &page))
			if page.State != tc.state {
				t.Fatalf("state = %s, want %s (%s)", page.State, tc.state, out)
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
	out, err := f.run(t, WorkerHistoryTool, "call-1", map[string]any{"worker": "surveyor"})
	testutil.FailErr(t, "history", err)
	var page struct {
		State string `json:"state"`
	}
	testutil.FailErr(t, "decode", json.Unmarshal([]byte(out), &page))
	if page.State != "idle" {
		t.Fatalf("after rejection: %s", out)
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
	_, err = f.run(t, ShelveOverlayTool, "call-1", map[string]any{"overlay_id": "result-job-1", "reason": "waits for the API freeze"})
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
	_, err := f.run(t, InstructWorkerTool, "call-1", map[string]any{"worker": "surveyor", "instructions": "recheck the encoder"})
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

// task starts a worker: a named record with the job as its first round,
// bound to the child session the job spawns. A replay starts nothing new and
// a name in use is refused before anything is enqueued.
func TestTaskStartsANamedWorker(t *testing.T) {
	f := newWorkerToolsFixture(t)
	gate := admissiontest.Allow()
	testutil.FailErr(t, "register task", RegisterTaskTool(f.reg, TaskToolDeps{Coordination: gate,
		Lanes: f.lanes, TaskReceipt: f.queue.reads.TaskReceipt,
		Queue: f.queue, Agents: orchestrationtest.Registry(t), Workers: DefaultWorkersConfig(), WorkerRecords: f.records, Reviews: f.ops,
		Plan: plantest.New(t, plantest.Deps(f.records)), ComposePrompt: testComposePrompt,
	}))
	args := map[string]any{"agent_type": "repo-researcher", "name": "scout", "scope": map[string]any{"mode": "read"},
		"brief": map[string]any{"goal": "Map the parser", "done_when": []any{"Entry points listed"}}}
	for _, denyWorker := range []bool{false, true} {
		gate.Allows = func(_ context.Context, session, _ string, worker bool) (bool, bool) {
			return denyWorker != worker, session == f.coord.SessionID
		}
		_, effects, err := f.runOut(t, "task", "call-1", args)
		wantReject(t, err, policycode.CoordinationRecordsProfileRequired.String())
		if effects.Dispatch != nil || countJobs(t, f.db) != 0 {
			t.Fatalf("dispatch despite missing coordination reads (worker=%t)", denyWorker)
		}
	}
	gate.Allows = admissiontest.Allow().Allows
	out, effects, err := f.runOut(t, "task", "call-1", args)
	testutil.FailErr(t, "task", err)
	var started struct {
		Worker string `json:"worker"`
		JobID  string `json:"-"`
	}
	testutil.FailErr(t, "decode", json.Unmarshal([]byte(out), &started))
	if started.Worker != "scout" || strings.Contains(out, "job_id") || effects.Dispatch == nil {
		t.Fatalf("task output = %s", out)
	}
	started.JobID = effects.Dispatch.WorkerID
	gate.Allows = func(context.Context, string, string, bool) (bool, bool) { return false, false }
	again, err := f.run(t, "task", "call-1", args)
	testutil.FailErr(t, "replay", err)
	if again != out || countJobs(t, f.db) != 1 {
		t.Fatalf("replay = %s (jobs %d)", again, countJobs(t, f.db))
	}
	gate.Allows = admissiontest.Allow().Allows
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

	_, err = f.run(t, "task", "call-2", args)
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

// A question is answered by naming the asking worker, in free text when it
// offered no options; a worker that is not asking has nothing to answer.
func TestAnswerDecisionByWorkerName(t *testing.T) {
	f := newWorkerToolsFixture(t)
	resolver := &answerStubResolver{}
	answers := &AnswerDecisionService{Queue: f.queue, Tasks: f.queue.reads, Decisions: f.decisions, Resolver: resolver, Shown: &shownOnce{taken: map[string]bool{}, hidden: map[string]bool{}}}
	testutil.FailErr(t, "register", RegisterAnswerDecisionTool(f.reg, AnswerDecisionToolDeps{Answer: answers, Workers: f.ops}))
	f.deliver(t, "job-1")
	_, err := f.run(t, "answer_decision", "call-0", map[string]any{"worker": "surveyor", "answer": "utf-8"})
	wantReject(t, err, policycode.DecisionNotFound.String())

	_, err = f.run(t, InstructWorkerTool, "call-1", map[string]any{"worker": "surveyor", "instructions": "check the encoder"})
	testutil.FailErr(t, "instruct", err)
	job := latestJob(t, f.db)
	if _, putErr := f.decisions.Put(t.Context(), api.WorkerDecisionRequest{ChildSessionID: "child", WorkerID: job, Question: "Which encoding does the caller expect?"}); putErr != nil {
		testutil.FailErr(t, "ask", putErr)
	}
	out, err := f.run(t, "answer_decision", "call-2", map[string]any{"worker": "surveyor", "answer": "UTF-8 without a byte-order mark"})
	testutil.FailErr(t, "answer", err)
	if !strings.Contains(out, `"worker":"surveyor"`) || len(resolver.appended) != 1 || !strings.Contains(resolver.appended[0].Content, "UTF-8 without a byte-order mark") {
		t.Fatalf("answer = %s, appended = %+v", out, resolver.appended)
	}
}

// Stopping names the worker: a working round is stopped, and a worker with
// nothing running is refused.
func TestWorkerCancelByName(t *testing.T) {
	f := newWorkerToolsFixture(t)
	testutil.FailErr(t, "register", RegisterWorkerCancelTool(f.reg, CancelToolDeps{Cancel: &CancelService{Queue: f.queue, Tasks: f.queue.reads}, Workers: f.ops}))
	f.deliver(t, "job-1")
	_, err := f.run(t, "worker_cancel", "call-0", map[string]any{"worker": "surveyor"})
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
	_, err := f.run(t, ShelveOverlayTool, "call-shelve", map[string]any{"overlay_id": "result-job-2", "reason": "later"})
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

type unreadableStoppedWorker struct{ *workerops.Service }

func (unreadableStoppedWorker) WorkerStoppedWithWorkLeft(context.Context, workerrecords.Actor, string) (string, bool, error) {
	return "", false, errors.New("database read failed")
}

// The review is admitted before its subject's worker is read, so a failed read is part of the reply.
func TestReviewStartsAndReportsAnUnreadableSubjectWorker(t *testing.T) {
	f := newWorkerToolsFixture(t)
	testutil.FailErr(t, "register task", RegisterTaskTool(f.reg, TaskToolDeps{Coordination: admissiontest.Allow(),
		Lanes: f.lanes,
		Queue: f.queue, Agents: orchestrationtest.Registry(t), Workers: DefaultWorkersConfig(), WorkerRecords: f.records,
		Reviews: unreadableStoppedWorker{f.ops}, Plan: plantest.New(t, plantest.Deps(f.records)), ComposePrompt: testComposePrompt,
	}))
	f.deliverWith(t, "job-1", "cp-1")
	out, err := f.run(t, "task", "review", map[string]any{"agent_type": "repo-researcher", "name": "checker", "scope": map[string]any{"mode": "read"},
		"review_of": "result-job-1", "brief": map[string]any{"goal": "Review the change", "done_when": []any{"Findings reported"}}})
	testutil.FailErr(t, "review", err)
	var reply struct {
		Status string `json:"status"`
		api.ResultWorkerState
	}
	testutil.FailErr(t, "decode", json.Unmarshal([]byte(out), &reply))
	if reply.Status != "enqueued" || reply.ResultWorkerState != (api.ResultWorkerState{Worker: "checker", WorkerStateUnavailable: true}) {
		t.Fatalf("reply = %s", out)
	}
}

// A review binds the exact result it names and accounts for it; only a
// delivered result with changes can be reviewed, and the reviewer's later
// rounds keep that subject while its agent stays sealed.
func TestTaskStartsAReviewerOnASealedResult(t *testing.T) {
	f := newWorkerToolsFixture(t)
	var accounted []string
	f.ops.Accounted = func(_ string, jobs []string) { accounted = append(accounted, jobs...) }
	testutil.FailErr(t, "register task", RegisterTaskTool(f.reg, TaskToolDeps{Coordination: admissiontest.Allow(),
		Lanes: f.lanes,
		Queue: f.queue, Tasks: f.queue.reads, Agents: orchestrationtest.Registry(t), Workers: DefaultWorkersConfig(),
		WorkerRecords: f.records, Reviews: f.ops, Plan: plantest.New(t, plantest.Deps(f.records)), ComposePrompt: testComposePrompt,
	}))
	review := func(call, handle string, extra map[string]any) error {
		args := map[string]any{"agent_type": "repo-researcher", "name": "checker-" + call, "scope": map[string]any{"mode": "read"},
			"review_of": handle, "brief": map[string]any{"goal": "Review the change", "done_when": []any{"Findings reported"}}}
		for k, v := range extra {
			args[k] = v
		}
		_, err := f.run(t, "task", call, args)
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
	if !reviewedAccounted || len(accounted) != 1 || accounted[0] != "job-1" {
		t.Fatalf("review did not account for its subject: %+v %v", ds, accounted)
	}

	// The reviewer's next round reads the same result; its agent is sealed.
	now := timelayout.Format(time.Now().UTC())
	_, err = f.db.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('checker-child', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'repo-researcher', ?, ?, ?, 'coord', NULL)`, testdbseed.DefaultProjectID, now, now, now)
	testutil.FailErr(t, "insert reviewer child", err)
	testutil.FailErr(t, "spawn reviewer child", f.queue.store.SetChildSessionID(t.Context(), rounds[0].JobID, "checker-child"))
	f.settleRound(t, reviewer.ID, rounds[0].JobID)
	_, err = f.run(t, InstructWorkerTool, "again", map[string]any{"worker": "checker-ok", "instructions": "check the tests too"})
	testutil.FailErr(t, "instruct reviewer", err)
	rounds, err = f.records.Rounds(t.Context(), f.coord, reviewer.ID)
	testutil.FailErr(t, "reviewer rounds", err)
	if next, ok, err := rounds[len(rounds)-1].Subject(); err != nil || len(rounds) != 2 || !ok || next != subject {
		t.Fatalf("second round subject = %+v", rounds)
	}
	f.settleRound(t, reviewer.ID, rounds[1].JobID)
	_, err = f.run(t, InstructWorkerTool, "become", map[string]any{"worker": "checker-ok", "instructions": "fix it", "agent_type": "implementer"})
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
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Data["merge_status"] != "rejected" || reject.Data["worker"] != "surveyor" {
		t.Fatalf("refusal data = %+v", reject)
	}
}

func TestWorkerHistoryToolPagesBeforeRoundAndBeforePreservingUnread(t *testing.T) {
	f := newWorkerToolsFixture(t)
	childActor := workerrecords.Actor{SessionID: "child", Role: workerrecords.RoleWorker, PrincipalID: "child"}
	f.deliver(t, "job-01")
	for i := 2; i <= 25; i++ {
		jobID := fmt.Sprintf("job-%02d", i)
		_, err := f.run(t, InstructWorkerTool, fmt.Sprintf("inst-%02d", i), map[string]any{
			"worker": "surveyor", "instructions": fmt.Sprintf("round %02d", i),
		})
		testutil.FailErr(t, "instruct", err)
		created := latestJob(t, f.db)
		_ = jobID
		report, _ := json.Marshal(api.WorkerResult{Status: "complete", CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"}})
		now := timelayout.Format(time.Now().UTC())
		_, err = f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'complete', result_json = ?, completed_at = ? WHERE id = ?`, string(report), now, created)
		testutil.FailErr(t, "complete job", err)
		_, err = f.db.ExecContext(t.Context(), `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', ?)`, "result-"+created, created, now)
		testutil.FailErr(t, "insert result", err)
		_, err = db.New(f.db).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{
			SettledAt: db.NullString(now), JobID: created,
		})
		testutil.FailErr(t, "settle round", err)
	}
	_, err := f.run(t, InstructWorkerTool, "inst-26", map[string]any{
		"worker": "surveyor", "instructions": "round 26",
	})
	testutil.FailErr(t, "instruct 26", err)
	for i := range 30 {
		_, err := f.records.AppendMessage(t.Context(), childActor, workerrecords.Op{ID: fmt.Sprintf("wmsg-%02d", i)}, f.workerID, workerrecords.MessageSpec{
			Body: fmt.Sprintf("msg-%02d %s", i, strings.Repeat("z", 700)),
		})
		testutil.FailErr(t, "worker msg", err)
	}

	out1, err := f.run(t, WorkerHistoryTool, "hist-1", map[string]any{"worker": "surveyor"})
	testutil.FailErr(t, "worker_history p1", err)
	var p1 struct {
		Rounds      []map[string]any `json:"rounds"`
		Messages    []map[string]any `json:"messages"`
		Before      int64            `json:"before"`
		BeforeRound int64            `json:"before_round"`
	}
	testutil.FailErr(t, "decode p1", json.Unmarshal([]byte(out1), &p1))
	if len(p1.Rounds) != workerops.MaxHistoryRounds || p1.BeforeRound != 7 || p1.Before == 0 {
		t.Fatalf("p1 = rounds:%d before_round:%d before:%d", len(p1.Rounds), p1.BeforeRound, p1.Before)
	}

	out2, err := f.run(t, WorkerHistoryTool, "hist-2", map[string]any{
		"worker": "surveyor", "before_round": float64(p1.BeforeRound), "before": float64(p1.Before),
	})
	testutil.FailErr(t, "worker_history p2", err)
	var p2 struct {
		Rounds      []map[string]any `json:"rounds"`
		Messages    []map[string]any `json:"messages"`
		BeforeRound int64            `json:"before_round"`
	}
	testutil.FailErr(t, "decode p2", json.Unmarshal([]byte(out2), &p2))
	if len(p2.Rounds) != 6 || p2.BeforeRound != 0 || len(p2.Messages) == 0 {
		t.Fatalf("p2 = rounds:%d before_round:%d msgs:%d", len(p2.Rounds), p2.BeforeRound, len(p2.Messages))
	}

	seenRounds := make(map[int64]int)
	for _, r := range append(append([]map[string]any(nil), p2.Rounds...), p1.Rounds...) {
		ord, ok := r["round"].(float64)
		if !ok {
			t.Fatalf("round entry missing numeric round ordinal: %+v", r)
		}
		seenRounds[int64(ord)]++
	}
	if len(seenRounds) != 26 {
		t.Fatalf("distinct paged rounds = %d, want 26 (%v)", len(seenRounds), seenRounds)
	}
	for ord := int64(1); ord <= 26; ord++ {
		if seenRounds[ord] != 1 {
			t.Fatalf("round %d appeared %d times across pages, want 1", ord, seenRounds[ord])
		}
	}
	seenMsgs := make(map[int64]int)
	for _, m := range append(append([]map[string]any(nil), p2.Messages...), p1.Messages...) {
		seq, ok := m["seq"].(float64)
		if !ok {
			continue
		}
		seenMsgs[int64(seq)]++
		if seenMsgs[int64(seq)] != 1 {
			t.Fatalf("message seq %d duplicated across history pages", int64(seq))
		}
	}

	if _, err := f.run(t, WorkerHistoryTool, "hist-bad", map[string]any{"worker": "surveyor", "before_round": float64(0)}); err == nil {
		t.Fatal("expected rejection on non-positive before_round")
	}

	unread, err := f.records.Messages.ListOutstanding(t.Context(), f.coord, f.workerID, workerrecords.OutstandingOptions{Limit: 5, MaxBytes: workerrecords.MaxHistoryPageBytes})
	testutil.FailErr(t, "unread page", err)
	if len(unread.Messages) != 5 {
		t.Fatalf("worker_history cleared unread messages: got %d", len(unread.Messages))
	}
}

func TestInstructWorkerComposesAssignmentPrompt(t *testing.T) {
	f := newWorkerToolsFixture(t)
	f.deliver(t, "job-1")
	standing := api.WorkerTaskCharter{Goal: "Map the parser", DoneWhen: []string{"Entry points listed"}}
	_, err := f.records.SetCharter(t.Context(), f.coord, workerrecords.Op{ID: "charter"}, f.workerID, standing)
	testutil.FailErr(t, "set charter", err)
	var composedGoal string

	reg := tools.NewDefaultRegistry()
	failNext := true
	testutil.FailErr(t, "register", RegisterWorkerTools(reg, WorkerToolDeps{
		Lanes: f.lanes,
		Ops:   f.ops,
		Queue: f.queue,
		Tasks: f.queue.reads,
		Plan:  plantest.New(t, plantest.Deps(f.records)),
		ComposePrompt: func(_ context.Context, _ tools.ToolContext, agent string, charter api.WorkerTaskCharter, task *api.WorkerTask, _ *reviewcoverage.Binding) (string, error) {
			if failNext {
				return "", errors.New("prompt renderer unavailable")
			}
			composedGoal = charter.Goal
			return fmt.Sprintf("[%s] %s :: %s", agent, charter.Goal, task.Prompt), nil
		},
	}))
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "coord", ProjectID: testdbseed.DefaultProjectID, ToolCallID: "call-fail"},
		Source:   tools.InvocationSource{ActiveRootID: "root-id", Roots: []projectroot.RootRef{{ID: "root-id", Path: f.root, IsPrimary: true}}},
		Turn:     tools.InvocationTurn{TurnWorkerRoster: f.observedRoster(t)},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}
	if _, err := reg.Run(t.Context(), InstructWorkerTool, map[string]any{"worker": "surveyor", "instructions": "check retries"}, tctx); err == nil {
		t.Fatal("expected compose failure to abort instruct_worker")
	}
	if n := countJobs(t, f.db); n != 1 {
		t.Fatalf("failed compose enqueued a job: count=%d", n)
	}

	failNext = false
	effects := &tools.ToolInvocationOut{}
	tctx.Identity.ToolCallID = "call-ok"
	tctx.Effects.Out = effects
	_, err = reg.Run(t.Context(), InstructWorkerTool, map[string]any{"worker": "surveyor", "instructions": "check retries"}, tctx)
	testutil.FailErr(t, "instruct with composed prompt", err)
	if composedGoal != standing.Goal {
		t.Fatalf("instruct round composed goal %q, want the worker's goal %q", composedGoal, standing.Goal)
	}
	job, ok := f.queue.reads.Get(effects.Dispatch.WorkerID)
	if !ok || !strings.Contains(job.Prompt, "[repo-researcher]") || !strings.Contains(job.Prompt, "check retries") {
		t.Fatalf("composed job prompt = %+v", job)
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

func TestInstructWorkerQueuedStatesWorkerCardFact(t *testing.T) {
	f := newWorkerToolsFixture(t)
	startRunningRound(t, f, "job-running")

	effects := &tools.ToolInvocationOut{}
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "coord", ProjectID: testdbseed.DefaultProjectID, ToolCallID: "call-queued"},
		Source:   tools.InvocationSource{ActiveRootID: "root-id", Roots: []projectroot.RootRef{{ID: "root-id", Path: f.root, IsPrimary: true}}},
		Turn:     tools.InvocationTurn{TurnWorkerRoster: f.observedRoster(t)},
		Effects:  tools.InvocationEffects{Out: effects},
	}
	_, err := f.reg.Run(t.Context(), InstructWorkerTool, map[string]any{"worker": "surveyor", "instructions": "also check imports"}, tctx)
	testutil.FailErr(t, "queued instruct_worker", err)
	if effects.Dispatch != nil {
		t.Fatalf("queued instruction should not set Dispatch: %+v", effects.Dispatch)
	}
	if len(effects.CardFacts) != 1 || effects.CardFacts[0].Kind != api.ActionFactWorker || effects.CardFacts[0].State != "queued" || effects.CardFacts[0].Role != "repo-researcher" {
		t.Fatalf("queued instruction card facts = %+v, want worker{role:repo-researcher, state:queued}", effects.CardFacts)
	}
}

func TestInitialDispatchClassExcludesInstructWorker(t *testing.T) {
	if !toolcontract.InvocationClassesOf("task").Task {
		t.Fatal("task must belong to task_dispatch class")
	}
	if toolcontract.InvocationClassesOf(InstructWorkerTool).Task {
		t.Fatal("instruct_worker must not belong to task_dispatch class")
	}
	f := newWorkerToolsFixture(t)
	f.deliver(t, "job-1")
	effects := &tools.ToolInvocationOut{}
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "coord", ProjectID: testdbseed.DefaultProjectID, ToolCallID: "call-start-round2"},
		Source:   tools.InvocationSource{ActiveRootID: "root-id", Roots: []projectroot.RootRef{{ID: "root-id", Path: f.root, IsPrimary: true}}},
		Turn:     tools.InvocationTurn{TurnWorkerRoster: f.observedRoster(t)},
		Effects:  tools.InvocationEffects{Out: effects},
	}
	_, err := f.reg.Run(t.Context(), InstructWorkerTool, map[string]any{"worker": "surveyor", "instructions": "second round"}, tctx)
	testutil.FailErr(t, "instruct_worker round 2", err)
	if effects.Dispatch == nil || effects.Dispatch.WorkerID == "" || effects.Dispatch.WorkerID == "job-1" || effects.Dispatch.ChildSessionID != "child" {
		t.Fatalf("round 2 dispatch = %+v, want new job on same child session", effects.Dispatch)
	}
}

func TestWorkerCancelStatesGracefulAndFinalCardFacts(t *testing.T) {
	t.Run("graceful cancel states cancellation_requested", func(t *testing.T) {
		f := newWorkerToolsFixture(t)
		startRunningRound(t, f, "job-graceful")
		testutil.FailErr(t, "register cancel", RegisterWorkerCancelTool(f.reg, CancelToolDeps{
			Cancel:  &CancelService{Queue: f.queue, Tasks: f.queue.reads},
			Workers: f.ops,
		}))
		effects := &tools.ToolInvocationOut{}
		tctx := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "coord", ProjectID: testdbseed.DefaultProjectID, ToolCallID: "call-graceful"},
			Source:   tools.InvocationSource{ActiveRootID: "root-id", Roots: []projectroot.RootRef{{ID: "root-id", Path: f.root, IsPrimary: true}}},
			Effects:  tools.InvocationEffects{Out: effects},
		}
		_, err := f.reg.Run(t.Context(), "worker_cancel", map[string]any{"worker": "surveyor", "reason": "changing plan"}, tctx)
		testutil.FailErr(t, "graceful worker_cancel", err)
		if len(effects.CardFacts) != 1 || effects.CardFacts[0].Kind != api.ActionFactResult || effects.CardFacts[0].Outcome != "cancellation_requested" {
			t.Fatalf("graceful cancel card facts = %+v, want result{outcome:cancellation_requested}", effects.CardFacts)
		}
	})

	t.Run("immediate cancel states canceled", func(t *testing.T) {
		f := newWorkerToolsFixture(t)
		startRunningRound(t, f, "job-immediate")
		_, err := f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'pending' WHERE id = 'job-immediate'`)
		testutil.FailErr(t, "return the round to the queue", err)
		testutil.FailErr(t, "register cancel", RegisterWorkerCancelTool(f.reg, CancelToolDeps{
			Cancel:  &CancelService{Queue: f.queue, Tasks: f.queue.reads},
			Workers: f.ops,
		}))
		effects := &tools.ToolInvocationOut{}
		tctx := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "coord", ProjectID: testdbseed.DefaultProjectID, ToolCallID: "call-final"},
			Source:   tools.InvocationSource{ActiveRootID: "root-id", Roots: []projectroot.RootRef{{ID: "root-id", Path: f.root, IsPrimary: true}}},
			Effects:  tools.InvocationEffects{Out: effects},
		}
		_, err = f.reg.Run(t.Context(), "worker_cancel", map[string]any{"worker": "surveyor", "reason": "done"}, tctx)
		testutil.FailErr(t, "immediate worker_cancel", err)
		if len(effects.CardFacts) != 1 || effects.CardFacts[0].Kind != api.ActionFactResult || effects.CardFacts[0].Outcome != "canceled" {
			t.Fatalf("immediate cancel card facts = %+v, want result{outcome:canceled}", effects.CardFacts)
		}
	})
}

func TestInstructWorkerHandlerEnforcesObservedRosterAndPreservesReplay(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("known round, replay, stale newer round, absent worker, and unreadable roster", func(t *testing.T) {
		t.Parallel()
		f := newWorkerToolsFixture(t)
		f.deliver(t, "job-1")

		// Turn observed surveyor at round 1 (model passes ONLY worker and instructions).
		baseCtx := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "coord", ProjectID: testdbseed.DefaultProjectID, ToolCallID: "call-1"},
			Source:   tools.InvocationSource{ActiveRootID: "root-id", Roots: []projectroot.RootRef{{ID: "root-id", Path: f.root, IsPrimary: true}}},
			Turn:     tools.InvocationTurn{TurnWorkerRoster: tools.TurnWorkerRoster{Known: true, Rounds: map[string]int64{"surveyor": 1}}},
		}
		raw, err := f.reg.Run(ctx, InstructWorkerTool, map[string]any{"worker": "surveyor", "instructions": "continue audit"}, baseCtx)
		testutil.FailErr(t, "first instruct_worker", err)
		var first workerops.Receipt
		testutil.FailErr(t, "decode first receipt", json.Unmarshal([]byte(raw), &first))
		if first.Outcome != api.WorkerInstructOutcomeStarted || first.Round != 2 {
			t.Fatalf("first receipt = %+v, want started round 2", first)
		}

		// Replay of accepted ToolCallID succeeds even after round 2 or unreadable roster.
		replayCtx := baseCtx
		replayCtx.Turn.TurnWorkerRoster = tools.TurnWorkerRoster{Unreadable: true}
		replayRaw, err := f.reg.Run(ctx, InstructWorkerTool, map[string]any{"worker": "surveyor", "instructions": "continue audit"}, replayCtx)
		testutil.FailErr(t, "replay instruct_worker", err)
		var replayed workerops.Receipt
		testutil.FailErr(t, "decode replay receipt", json.Unmarshal([]byte(replayRaw), &replayed))
		if replayed != first {
			t.Fatalf("replayed receipt = %+v, want %+v", replayed, first)
		}

		// New tool call with stale observed round 1 after round 2 arrived -> StaleRoundChanged.
		staleCtx := baseCtx
		staleCtx.Identity.ToolCallID = "call-2-stale"
		var staleErr *toolrejection.ToolReject
		if _, err := f.reg.Run(ctx, InstructWorkerTool, map[string]any{"worker": "surveyor", "instructions": "stale sibling"}, staleCtx); !errors.As(err, &staleErr) || staleErr.Code != policycode.InstructWorkerStaleRound || !staleErr.BeforeEffect || staleErr.Data["reason"] != string(workerops.StaleRoundChanged) || staleErr.Data["expected_round"] != int64(1) || staleErr.Data["actual_round"] != int64(2) {
			t.Fatalf("stale call err = %v, want StaleRoundChanged(expected=1, actual=2)", err)
		}

		gc := oar.NewGuardContext()
		gc.ObservationData = staleErr.Data
		facts, err := oar.ProjectActivation(gc)
		testutil.FailErr(t, "project stale instruction", err)
		for _, key := range []string{"expected_round", "actual_round"} {
			if facts["paintedwolf."+key] != staleErr.Data[key] {
				t.Errorf("stale instruction lost %s", key)
			}
		}

		// Failed affordance read (Unreadable: true) must refuse with StaleRoundUnreadable.
		unreadableCtx := baseCtx
		unreadableCtx.Identity.ToolCallID = "call-3-unreadable"
		unreadableCtx.Turn.TurnWorkerRoster = tools.TurnWorkerRoster{Unreadable: true}
		staleErr = nil
		if _, err := f.reg.Run(ctx, InstructWorkerTool, map[string]any{"worker": "surveyor", "instructions": "blind steer"}, unreadableCtx); !errors.As(err, &staleErr) || staleErr.Code != policycode.InstructWorkerStaleRound || !staleErr.BeforeEffect || staleErr.Data["reason"] != string(workerops.StaleRoundUnreadable) || staleErr.Data["actual_round"] != int64(2) {
			t.Fatalf("unreadable roster err = %v, want StaleRoundUnreadable(actual=2)", err)
		}

		// Worker absent from known observed roster (appeared after request construction) -> StaleRoundUnobserved.
		absentCtx := baseCtx
		absentCtx.Identity.ToolCallID = "call-4-absent"
		absentCtx.Turn.TurnWorkerRoster = tools.TurnWorkerRoster{Known: true, Rounds: map[string]int64{}}
		staleErr = nil
		if _, err := f.reg.Run(ctx, InstructWorkerTool, map[string]any{"worker": "surveyor", "instructions": "unobserved worker"}, absentCtx); !errors.As(err, &staleErr) || staleErr.Code != policycode.InstructWorkerStaleRound || !staleErr.BeforeEffect || staleErr.Data["reason"] != string(workerops.StaleRoundUnobserved) || staleErr.Data["actual_round"] != int64(2) {
			t.Fatalf("absent worker err = %v, want StaleRoundUnobserved(actual=2)", err)
		}
	})

	t.Run("roundless worker observed at 0 acquiring round 1 before dispatch is refused", func(t *testing.T) {
		t.Parallel()
		f := newWorkerToolsFixture(t)
		// Turn compiled while surveyor had 0 rounds (ordinal 0), then round 1 arrived before dispatch.
		f.deliver(t, "job-1")
		ctxRoundless := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "coord", ProjectID: testdbseed.DefaultProjectID, ToolCallID: "call-roundless"},
			Source:   tools.InvocationSource{ActiveRootID: "root-id", Roots: []projectroot.RootRef{{ID: "root-id", Path: f.root, IsPrimary: true}}},
			Turn:     tools.InvocationTurn{TurnWorkerRoster: tools.TurnWorkerRoster{Known: true, Rounds: map[string]int64{"surveyor": 0}}},
		}
		var staleErr *toolrejection.ToolReject
		if _, err := f.reg.Run(ctx, InstructWorkerTool, map[string]any{"worker": "surveyor", "instructions": "first instruction"}, ctxRoundless); !errors.As(err, &staleErr) || staleErr.Code != policycode.InstructWorkerStaleRound || !staleErr.BeforeEffect || staleErr.Data["reason"] != string(workerops.StaleRoundChanged) || staleErr.Data["expected_round"] != int64(0) || staleErr.Data["actual_round"] != int64(1) {
			t.Fatalf("roundless->round1 err = %v, want StaleRoundChanged(expected=0, actual=1)", err)
		}
	})

	t.Run("zero TurnWorkerRoster fails closed and leaves durable state unchanged", func(t *testing.T) {
		t.Parallel()
		f := newWorkerToolsFixture(t)
		f.deliver(t, "job-1")
		jobsBefore := countJobs(t, f.db)
		zeroCtx := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "coord", ProjectID: testdbseed.DefaultProjectID, ToolCallID: "call-zero-roster"},
			Source:   tools.InvocationSource{ActiveRootID: "root-id", Roots: []projectroot.RootRef{{ID: "root-id", Path: f.root, IsPrimary: true}}},
		}
		var staleErr *toolrejection.ToolReject
		if _, err := f.reg.Run(ctx, InstructWorkerTool, map[string]any{"worker": "surveyor", "instructions": "unobserved steer"}, zeroCtx); !errors.As(err, &staleErr) || staleErr.Code != policycode.InstructWorkerStaleRound || !staleErr.BeforeEffect || staleErr.Data["reason"] != string(workerops.StaleRoundUnreadable) || staleErr.Data["actual_round"] != int64(1) {
			t.Fatalf("zero roster err = %v, want StaleRoundUnreadable(actual=1)", err)
		}
		// Unreadable takes precedence even if Known and matching round are also set.
		bothCtx := zeroCtx
		bothCtx.Identity.ToolCallID = "call-both-flags"
		bothCtx.Turn.TurnWorkerRoster = tools.TurnWorkerRoster{Unreadable: true, Known: true, Rounds: map[string]int64{"surveyor": 1}}
		staleErr = nil
		if _, err := f.reg.Run(ctx, InstructWorkerTool, map[string]any{"worker": "surveyor", "instructions": "unreadable precedence"}, bothCtx); !errors.As(err, &staleErr) || staleErr.Code != policycode.InstructWorkerStaleRound || !staleErr.BeforeEffect || staleErr.Data["reason"] != string(workerops.StaleRoundUnreadable) || staleErr.Data["actual_round"] != int64(1) {
			t.Fatalf("both Unreadable+Known err = %v, want StaleRoundUnreadable(actual=1)", err)
		}
		if got := countJobs(t, f.db); got != jobsBefore {
			t.Fatalf("zero roster rejection enqueued job: count=%d want %d", got, jobsBefore)
		}
		rounds, err := f.records.Rounds(ctx, f.coord, f.workerID)
		testutil.FailErr(t, "rounds after zero-roster reject", err)
		if len(rounds) != 1 {
			t.Fatalf("zero roster rejection changed rounds count=%d want 1", len(rounds))
		}
	})
}

// Every field worker_history returns is a column of workers or worker_rounds or a recorded drop.
func TestWorkerHistoryIsAccountedByRecordRelations(t *testing.T) {
	recordtest.AccountFields(t,
		[]reflect.Type{
			reflect.TypeFor[workerHistoryResult](),
			reflect.TypeFor[workerHistoryRound](),
			reflect.TypeFor[workerHistoryMessage](),
		},
		recordtest.Rows{
			reflect.TypeFor[workerHistoryResult]():  recordrelations.Workers,
			reflect.TypeFor[workerHistoryRound]():   recordrelations.WorkerRounds,
			reflect.TypeFor[workerHistoryMessage](): recordrelations.WorkerRounds,
		},
		recordrelations.Workers,
		recordrelations.WorkerRounds,
	)
}

// A repeated call opens no second round, and says that the first one runs or
// ran only while its job is not canceled.
func TestARepeatedCallAnswersFromTheJobAsItStands(t *testing.T) {
	task := map[string]any{"agent_type": "repo-researcher", "name": "scout", "scope": map[string]any{"mode": "read"},
		"brief": map[string]any{"goal": "Map the parser", "done_when": []any{"Entry points listed"}}}
	type step = func(*testing.T, *workerToolsFixture, string)
	calls := map[string]struct {
		tool, worker string
		args         map[string]any
		receipts     bool
	}{
		"instruct_worker":          {tool: InstructWorkerTool, worker: "surveyor", args: map[string]any{"worker": "surveyor", "instructions": "look again"}},
		"task":                     {tool: "task", worker: "scout", args: task},
		"task with stored receipt": {tool: "task", worker: "scout", args: task, receipts: true},
	}
	claim := func(t *testing.T, f *workerToolsFixture, jobID string) {
		t.Helper()
		claimed, err := f.queue.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal})
		testutil.FailErr(t, "claim", err)
		if claimed == nil || claimed.ID != jobID {
			t.Fatalf("claimed %+v, want %s", claimed, jobID)
		}
	}
	cancel := func(t *testing.T, f *workerToolsFixture, jobID string) {
		t.Helper()
		testutil.FailErr(t, "cancel", f.queue.Cancel(t.Context(), jobID, nil))
	}
	complete := func(t *testing.T, f *workerToolsFixture, jobID string) {
		t.Helper()
		f.settleRound(t, "", jobID)
	}
	since := map[string]struct {
		then []step
		want api.WorkerStatus
	}{
		"nothing":               {want: api.WorkerStatusPending},
		"it runs":               {then: []step{claim}, want: api.WorkerStatusRunning},
		"it is complete":        {then: []step{claim, complete}, want: api.WorkerStatusComplete},
		"canceled in line":      {then: []step{cancel}, want: api.WorkerStatusCanceled},
		"canceled while it ran": {then: []step{claim, cancel}, want: api.WorkerStatusCanceled},
	}
	for name, call := range calls {
		for event, after := range since {
			t.Run(name+"/"+event, func(t *testing.T) {
				f := newWorkerToolsFixture(t)
				queue := f.queue
				deps := TaskToolDeps{Coordination: admissiontest.Allow(), Queue: queue, Agents: orchestrationtest.Registry(t), Workers: DefaultWorkersConfig(), WorkerRecords: f.records, Reviews: f.ops,
					Plan: plantest.New(t, plantest.Deps(f.records)), ComposePrompt: testComposePrompt}
				if call.receipts {
					deps.TaskReceipt = f.queue.reads.TaskReceipt
				}
				testutil.FailErr(t, "register task", RegisterTaskTool(f.reg, deps))
				f.deliver(t, "job-1")
				if _, err := f.run(t, call.tool, "call-1", call.args); err != nil {
					t.Fatalf("first call = %v", err)
				}
				var jobID string
				testutil.FailErr(t, "find the job", f.db.QueryRowContext(t.Context(), `SELECT id FROM worker_jobs WHERE id != 'job-1'`).Scan(&jobID))
				for _, then := range after.then {
					then(t, f, jobID)
				}

				out, err := f.run(t, call.tool, "call-1", call.args)
				job, ok := f.queue.reads.Get(jobID)
				if !ok || job.Status != after.want || countJobs(t, f.db) != 2 {
					t.Fatalf("job after the repeated call = %+v (jobs %d), want %s and no other job", job, countJobs(t, f.db), after.want)
				}
				if job.Status == api.WorkerStatusCanceled {
					if rej := toolrejection.AsToolReject(err); rej == nil || rej.Code != policycode.WorkerRoundCanceled {
						t.Fatalf("repeated call for a canceled round = %s, %v", out, err)
					}
					return
				}
				testutil.FailErr(t, "repeated call", err)
				if call.tool != InstructWorkerTool {
					return
				}
				var receipt workerops.Receipt
				testutil.FailErr(t, "decode", json.Unmarshal([]byte(out), &receipt))
				w, err := f.records.Resolve(t.Context(), f.coord, call.worker)
				testutil.FailErr(t, "resolve", err)
				now, err := f.ops.Reader.Read(t.Context(), f.coord, w)
				testutil.FailErr(t, "read", err)
				if receipt.State != now.View.State {
					t.Fatalf("repeated call says %q, the worker is %q", receipt.State, now.View.State)
				}
			})
		}
	}
}

func TestInstructReplayRequiresTheOriginalInstruction(t *testing.T) {
	for _, state := range []string{"running", "delivered"} {
		t.Run(state, func(t *testing.T) {
			f := newWorkerToolsFixture(t)
			if state == "running" {
				startRunningRound(t, f, "job-1")
			} else {
				f.deliver(t, "job-1")
			}
			args := map[string]any{"worker": "surveyor", "instructions": "check imports"}
			first, err := f.run(t, InstructWorkerTool, "call-1", args)
			testutil.FailErr(t, "record instruction", err)
			read := func() workerrecords.Worker {
				w, err := f.records.Worker(t.Context(), f.coord, f.workerID)
				testutil.FailErr(t, "read worker", err)
				return w
			}
			before, jobs := read(), countJobs(t, f.db)
			for key, changed := range map[string]string{"instructions": "check exports", "brief": "new goal", "agent_type": "implementer"} {
				revised := map[string]any{"worker": "surveyor", "instructions": args["instructions"], key: changed}
				raw, effects, err := f.runOut(t, InstructWorkerTool, "call-1", revised)
				if !errors.Is(err, workerrecords.ErrOperationConflict) || effects.Dispatch != nil || effects.Instruction != nil {
					t.Fatalf("revised %s: receipt=%s effects=%+v err=%v", key, raw, effects, err)
				}
			}
			replay, err := f.run(t, InstructWorkerTool, "call-1", args)
			testutil.FailErr(t, "repeat original instruction", err)
			if after := read(); replay != first || !reflect.DeepEqual(before, after) || countJobs(t, f.db) != jobs {
				t.Fatalf("replay=%s first=%s worker before=%+v after=%+v", replay, first, before, after)
			}
		})
	}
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
