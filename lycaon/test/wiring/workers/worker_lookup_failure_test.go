package workers

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/session/profiles"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

type failFirstWorkspaceTaskRead struct {
	*worker.TaskReads
	job        string
	afterSpawn bool
	fault      error
	reads      int
}

func (r *failFirstWorkspaceTaskRead) ReadTask(ctx context.Context, id string) (*api.WorkerTask, bool, error) {
	task, found, err := r.TaskReads.ReadTask(ctx, id)
	if id == r.job && err == nil && found && (!r.afterSpawn || task.ChildSessionID != "") {
		r.reads++
		if r.reads == 1 {
			if r.fault != nil {
				return nil, false, r.fault
			}
			return nil, false, errors.New("task lookup failed")
		}
	}
	return task, found, err
}

func TestWorkerTaskLookupFailureStopsReadScopedTurn(t *testing.T) {
	f := newWorkerFlow(t, "worker-lookup-failure")
	f.seed("main.go", "package main\n")
	agent := orchestration.ProfileRepoResearcher
	f.scripts.Push(agent, api.ToolCall{ID: "lookup-probe", Name: "command", Args: map[string]any{"command": "pwd"}})
	f.start("reader", agent, "Inspect the project.")
	q := f.h.Workers.Queue
	task, err := q.ClaimNext(f.ctx, worker.ClaimRequest{ProjectID: f.sess.ProjectID, ExecutionTarget: api.ExecutionTargetLocal, ClaimedBy: "lookup-failure-test"})
	testutil.FailErr(t, "claim read-scoped task", err)
	if task == nil || task.EffectiveScope().Mode != api.TaskScopeModeRead {
		t.Fatal("expected a claimed read-scoped task")
	}
	reader := &failFirstWorkspaceTaskRead{TaskReads: f.h.Workers.Tasks, job: task.ID, afterSpawn: true}
	f.h.Sessions.Manager.Workers.Workspaces.SetTasks(reader)
	_, runErr := wiring.WiringWorkerExecutor(f.h).Execute(f.ctx, *task, worker.RunContextForTask(*task, f.dir))
	if runErr == nil || reader.reads != 1 {
		t.Fatalf("wanted a failed turn after one workspace task lookup, failed=%t reads=%d", runErr != nil, reader.reads)
	}
	won, err := q.Fail(f.ctx, task, runErr)
	testutil.FailErr(t, "settle failed worker", err)
	settled, ok := f.h.Workers.Tasks.Get(task.ID)
	if !won || !ok || settled == nil || settled.Status != api.WorkerStatusFailed || settled.Failure == nil || settled.Failure.Code != string(api.ApiErrorCodeWorkerWorkspaceUnavailable) {
		t.Fatal("settled task did not carry the workspace-unavailable failure")
	}
	if settled.ChildSessionID == "" {
		t.Fatal("worker did not enter its child session")
	}
	var receipts int
	err = f.h.DB.QueryRowContext(f.ctx, "SELECT COUNT(*) FROM invocation_receipts WHERE session_id = ?", settled.ChildSessionID).Scan(&receipts)
	testutil.FailErr(t, "count child tool calls", err)
	if receipts != 0 {
		t.Errorf("worker dispatched %d tool calls after the failed lookup", receipts)
	}
}

type instructionReads struct {
	fail  string
	fault error
}

func (r *instructionReads) read(name string) error {
	if name != r.fail {
		return nil
	}
	r.fail = ""
	return r.fault
}

func (r *instructionReads) Self(context.Context, workerrecords.Actor) (workerrecords.Worker, error) {
	return workerrecords.Worker{WorkflowRunID: "run", WorkflowWorkID: "survey", Criteria: []string{"inspect"}}, r.read("record")
}

func (r *instructionReads) Get(context.Context, string) (*api.WorkflowRun, error) {
	return &api.WorkflowRun{WorkflowID: "implement", CurrentPhase: "execute"}, r.read("workflow")
}

type instructionProfile struct {
	profiles.AgentProfileResolver
	reads *instructionReads
}

func (p instructionProfile) Get(id string) (agentdef.Profile, error) {
	if err := p.reads.read("profile"); err != nil {
		return agentdef.Profile{}, err
	}
	return p.AgentProfileResolver.Get(id)
}

func TestWorkerInstructionReadStopsBeforeModel(t *testing.T) {
	for _, name := range []string{"task", "profile", "record", "review", "workflow"} {
		t.Run(name, func(t *testing.T) { checkInstructionRead(t, name) })
	}
}

func checkInstructionRead(t *testing.T, name string) {
	t.Helper()
	ctx := t.Context()
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{
		{Pattern: ".", Text: wiring.MockWorkerCompletionJSON("complete", "Surveyed.", []string{"survey"})},
	}}))
	h := wiring.BuildForTest(t, wiring.WithLLMClient(rec), wiring.WithoutCoordinatorLoop())
	dir := t.TempDir()
	parent, err := h.CreateHarnessSession(t, api.CreateSessionRequest{}, dir)
	testutil.FailErr(t, "create session", err)
	child, err := h.Sessions.Manager.Workers.SpawnChild(ctx, parent.ID, api.SpawnChildRequest{AgentType: orchestration.ProfileRepoResearcher, Prompt: "survey"})
	testutil.FailErr(t, "spawn worker", err)
	id := bindLegToolsJob(t, h, child, child.AgentType, dir)
	q := h.Workers.Queue
	claim := func() *api.WorkerTask {
		t.Helper()
		task, err := q.ClaimNext(ctx, worker.ClaimRequest{ProjectID: parent.ProjectID, ExecutionTarget: api.ExecutionTargetLocal, ClaimedBy: "survey"})
		testutil.FailErr(t, "claim job", err)
		if task == nil || task.ID != id {
			t.Fatalf("unexpected claim %+v", task)
		}
		return task
	}
	task := claim()
	fault := errors.New("instruction storage unavailable")
	reads := &instructionReads{fail: name, fault: fault}
	loader := h.Workers.ContextLoader
	loader.Records, loader.Runs = reads, reads
	agents := loader.AgentsFor
	loader.AgentsFor = func(sess *api.Session) profiles.AgentProfileResolver {
		return instructionProfile{agents(sess), reads}
	}
	if name == "task" {
		h.Sessions.Manager.Workers.Workspaces.SetTasks(&failFirstWorkspaceTaskRead{TaskReads: h.Workers.Tasks, job: id, fault: fault})
	}
	loader.ReviewSubject = func(context.Context, string) (string, string, bool, error) {
		return "builder", "result", true, reads.read("review")
	}
	exec := wiring.WiringWorkerExecutor(h)
	_, err = exec.Execute(ctx, *task, worker.RunContextForTask(*task, dir))
	if !errors.Is(err, workerworkspace.ErrTaskUnread) || !errors.Is(err, fault) || len(rec.AllRequests()) != 0 {
		t.Fatalf("failed read err=%v requests=%d", err, len(rec.AllRequests()))
	}
	won, err := q.Retry(ctx, task, err)
	testutil.FailErr(t, "return job", err)
	if !won {
		t.Fatal("failed attempt lost its claim")
	}
	task = claim()
	_, err = exec.Execute(ctx, *task, worker.RunContextForTask(*task, dir))
	testutil.FailErr(t, "execute repaired job", err)
	if len(rec.AllRequests()) == 0 {
		t.Fatal("no request after repair")
	}
	leg, err := loader.BuildWorkerPromptContext(workercontext.WithJob(ctx, id), child.ID, child)
	testutil.FailErr(t, "read repaired instructions", err)
	if leg.LegID != "survey" || leg.PhaseID != "execute" || leg.WorkflowID != "implement" || leg.ReviewWorker != "builder" || leg.ReviewHandle != "result" || len(leg.CompletionCriteria) != 1 {
		t.Fatalf("incomplete repaired leg %+v", leg)
	}
}
