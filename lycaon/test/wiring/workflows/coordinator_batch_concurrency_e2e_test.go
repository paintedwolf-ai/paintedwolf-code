package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/test/wiring"

	"github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

const batchConcurrencyUserPrompt = "BATCH_THREE_PARALLEL_SCOUTS"

type batchThenWait struct {
	calls []api.ToolCall
	step  atomic.Int32
}

func (b *batchThenWait) Complete(context.Context, modelcall.CompletionRequest) (*modelcall.Completion, error) {
	switch b.step.Add(1) {
	case 1:
		return &modelcall.Completion{ToolCalls: b.calls}, nil
	case 2:
		return &modelcall.Completion{
			ToolCalls: []api.ToolCall{{
				ID: "await-workers", Name: "wait",
				Args: map[string]any{"conditions": []any{map[string]any{"kind": "all_workers_idle"}}},
			}},
		}, nil
	default:
		return nil, fmt.Errorf("unexpected coordinator request before workers settle")
	}
}

func (b *batchThenWait) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	out, err := b.Complete(ctx, req)
	if err != nil {
		return nil, err
	}
	ch := make(chan modelcall.StreamChunk, 1)
	ch <- modelcall.StreamChunk{Content: out.Content, ToolCalls: out.ToolCalls, Done: true}
	close(ch)
	return ch, nil
}

func batchThreeTaskMock() *batchThenWait {
	return &batchThenWait{calls: []api.ToolCall{
		{ID: "tc1", Name: "task", Args: wiring.TaskToolArgs("repo-researcher", "Survey lockfiles and package manifests.")},
		{ID: "tc2", Name: "task", Args: wiring.TaskToolArgs("path-explorer", "Map src/ structure with line-cited excerpts.")},
		{ID: "tc3", Name: "task", Args: wiring.TaskToolArgs("implementer", "Document the package entry point in main.go.")},
	}}
}

func batchTaskAndReadMock() *batchThenWait {
	return &batchThenWait{calls: []api.ToolCall{
		{ID: "tc1", Name: "task", Args: wiring.TaskToolArgs("path-explorer", "List top-level paths under src/.")},
		{ID: "tc2", Name: "command", Args: map[string]any{"command": "cat README.md"}},
	}}
}

func submitBatch(t *testing.T, h *wiring.Harness, sess *api.Session, rec *llmtest.RecordingClient, text string) []api.Message {
	t.Helper()
	_, promptErr := h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, text)
	msgs, err := h.Sessions.Manager.Runner.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "batch transcript", err)
	requests := rec.AllRequests()
	for i, req := range requests {
		d := req.Debug
		t.Logf("request %d session=%s profile=%s purpose=%s iteration=%d", i, d.SessionID, d.ProfileID, d.Purpose, d.Iteration)
		if d.SessionID != sess.ID || req.Composition != modelcall.CompositionConversation {
			t.Errorf("request %d outside coordinator session %s", i, sess.ID)
		}
	}
	for _, msg := range msgs {
		if r := msg.ToolResult; r != nil {
			t.Logf("tool=%s call=%s outcome=%s codes=%v completion=%+v", r.Tool, r.ToolCallID, r.Outcome, r.Codes, r.Completion)
		}
	}
	lease, ok, err := (&await.Store{DB: h.DB}).ForSession(t.Context(), sess.ID)
	testutil.FailErr(t, "wait lease", err)
	sleep, armed := h.Sessions.Manager.Runner.Coordinator.CoordinatorLoop().Waits.ActiveSleepRecord(sess.ID)
	if promptErr != nil || len(requests) != 2 {
		jobs, jobErr := h.Workers.Queue.ListBySession(t.Context(), sess.ProjectID, sess.ID, api.WorkerStatusPending)
		t.Fatalf("want batch then wait, got %d requests, err=%v, lease=%+v sleep=%+v pending=%d jobErr=%v", len(requests), promptErr, lease, sleep, len(jobs), jobErr)
	}
	if !ok || lease.SessionID != sess.ID || lease.ToolCallID != "await-workers" || len(lease.Conditions) != 1 || lease.Conditions[0].Kind != "all_workers_idle" {
		t.Fatalf("coordinator wait = %+v", lease)
	}
	if !armed || sleep.LeaseID != lease.ID || sleep.ToolCallID != lease.ToolCallID {
		t.Fatalf("coordinator sleep = %+v, want armed lease %s", sleep, lease.ID)
	}
	return msgs
}

func requireBatchJobs(t *testing.T, h *wiring.Harness, sess *api.Session, msgs []api.Message, roles ...string) []api.WorkerTask {
	t.Helper()
	jobs, err := h.Workers.Queue.ListBySession(t.Context(), sess.ProjectID, sess.ID, api.WorkerStatusPending)
	testutil.FailErr(t, "pending jobs", err)
	if len(jobs) != len(roles) {
		t.Fatalf("pending jobs = %d, want %d", len(jobs), len(roles))
	}
	requireDispatches(t, msgs, jobs, 0)
	byCall := map[string]string{}
	for _, job := range jobs {
		if job.ParentSessionID != sess.ID || job.ID == "" {
			t.Fatalf("job outside wait scope: %+v", job)
		}
		byCall[job.SourceToolCallID] = job.AgentType
	}
	for i, role := range roles {
		if got := byCall[fmt.Sprintf("tc%d", i+1)]; got != role {
			t.Fatalf("task %d dispatched %q, want %q", i+1, got, role)
		}
	}
	return jobs
}

func batchOverCapTaskMock() *batchThenWait {
	calls := make([]api.ToolCall, spawn.MaxInFlightTaskWorkers+1)
	for i := range calls {
		calls[i] = api.ToolCall{
			ID:   fmt.Sprintf("tc%d", i+1),
			Name: "task",
			Args: wiring.TaskToolArgs("path-explorer", fmt.Sprintf("Survey package %d", i+1)),
		}
	}
	return &batchThenWait{calls: calls}
}

func requireDispatches(t *testing.T, msgs []api.Message, jobs []api.WorkerTask, wantRefused int) {
	t.Helper()
	dispatched := map[string]*api.WorkerDispatch{}
	refused := 0
	for _, msg := range msgs {
		result := msg.ToolResult
		if result == nil || result.Tool != "task" {
			continue
		}
		if result.Outcome == api.ToolResultOutcomeRejected && result.Dispatch == nil && slices.Contains(result.Codes, workeradmission.CoordinatorWorkerInFlightCode) {
			refused++
			continue
		}
		if result.Outcome != api.ToolResultOutcomeCompleted || result.Dispatch == nil || dispatched[result.ToolCallID] != nil {
			t.Fatalf("unexpected task result: %+v", result)
		}
		dispatched[result.ToolCallID] = result.Dispatch
	}
	if len(dispatched) != len(jobs) || refused != wantRefused {
		t.Fatalf("dispatches/refusals = %d/%d, want %d/%d", len(dispatched), refused, len(jobs), wantRefused)
	}
	for _, job := range jobs {
		d := dispatched[job.SourceToolCallID]
		if d == nil || d.WorkerID != job.ID || d.AgentType != job.AgentType || d.ChildSessionID != job.ChildSessionID {
			t.Fatalf("dispatch = %+v, pending job = %+v", d, job)
		}
		delete(dispatched, job.SourceToolCallID)
	}
}

func TestCoordinatorBatchThreeTasksAndFollowUpE2E(t *testing.T) {
	rec := llmtest.NewRecordingClient(batchThreeTaskMock())
	h := wiring.BuildForTest(t, wiring.WithLLMClient(rec))
	ctx := context.Background()
	dir := t.TempDir()
	wiring.WriteTestProjectApprovalsAllowWrite(t, dir)
	testutil.FailErr(t, "write README", writeReadme(t, dir))

	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{}, dir)
	testutil.FailErr(t, "create session", err)
	h.SeedProgress(t, ctx, sess.ID)

	var roster atomic.Value
	read := h.Sessions.Manager.Coordinator.Assembly.WorkerRoster
	h.Sessions.Manager.SetWorkerRoster(func(ctx context.Context, id string) ([]map[string]any, int, error) {
		rows, omitted, err := read(ctx, id)
		if id == sess.ID && len(rec.AllRequests()) == 1 {
			if err != nil || omitted != 0 || len(rows) != 3 {
				t.Errorf("follow-up roster rows = %d, omitted = %d, err = %v", len(rows), omitted, err)
			}
			names := map[string]string{}
			for _, row := range rows {
				name, _ := row["name"].(string)
				agent, _ := row["agent"].(string)
				names[name] = agent
			}
			roster.Store(names)
		}
		return rows, omitted, err
	})

	msgs := submitBatch(t, h, sess, rec, batchConcurrencyUserPrompt)
	jobs := requireBatchJobs(t, h, sess, msgs, "repo-researcher", "path-explorer", "implementer")
	names, _ := roster.Load().(map[string]string)
	if len(names) != len(jobs) {
		t.Fatalf("follow-up roster = %v, want %d distinct workers", names, len(jobs))
	}
	for _, job := range jobs {
		if job.WorkerName == "" || names[job.WorkerName] != job.AgentType {
			t.Fatalf("pending job %+v missing from follow-up roster %v", job, names)
		}
		delete(names, job.WorkerName)
	}
}

func TestCoordinatorBatchTaskAndReadFollowUpE2E(t *testing.T) {
	rec := llmtest.NewRecordingClient(batchTaskAndReadMock())
	h := wiring.BuildForTest(t, wiring.WithLLMClient(rec))
	ctx := context.Background()
	dir := t.TempDir()
	if err := writeReadme(t, dir); err != nil {
		testutil.FailErr(t, "writeReadme", err)
	}

	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{}, dir)
	testutil.FailErr(t, "create session", err)
	h.SeedProgress(t, ctx, sess.ID)

	msgs := submitBatch(t, h, sess, rec, "BATCH_TASK_AND_READ")
	readCompleted := false
	for _, msg := range msgs {
		if msg.ToolResult == nil || msg.ToolResult.Tool != "command" || msg.ToolResult.ToolCallID != "tc2" {
			continue
		}
		outcome := h.SettledCommandOutcome(t, sess.ID, msg.ToolResult.Content)
		if outcome.Status != 0 || outcome.CompletedEffects != 0 || outcome.UncertainEffects != 0 || outcome.Stdout != "# batch read fixture\n" {
			t.Fatalf("command read = %+v", outcome)
		}
		readCompleted = true
	}
	if !readCompleted {
		t.Fatal("expected completed command read in the batch")
	}

	requireBatchJobs(t, h, sess, msgs, "path-explorer")
}

func TestCoordinatorBatchOverCapRejectedInSameTurnE2E(t *testing.T) {
	rec := llmtest.NewRecordingClient(batchOverCapTaskMock())
	h := wiring.BuildForTest(t, wiring.WithLLMClient(rec))
	ctx := context.Background()
	dir := t.TempDir()
	testutil.FailErr(t, "write README", writeReadme(t, dir))

	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{}, dir)
	testutil.FailErr(t, "create session", err)
	h.SeedProgress(t, ctx, sess.ID)

	msgs := submitBatch(t, h, sess, rec, "BATCH_OVER_CAP")
	inFlight, err := h.Workers.Queue.ListBySession(ctx, sess.ProjectID, sess.ID, api.WorkerStatusPending, api.WorkerStatusRunning)
	testutil.FailErr(t, "ListBySession", err)
	if len(inFlight) != spawn.MaxInFlightTaskWorkers {
		t.Fatalf("queue in-flight = %d want cap %d", len(inFlight), spawn.MaxInFlightTaskWorkers)
	}
	requireDispatches(t, msgs, inFlight, 1)
}

func TestCoordinatorPackBoardShowsInFlightRosterE2E(t *testing.T) {
	rec := llmtest.NewRecordingClient(batchThreeTaskMock())
	h := wiring.BuildForTest(t, wiring.WithLLMClient(rec))
	ctx := context.Background()
	dir := t.TempDir()
	testutil.FailErr(t, "write README", writeReadme(t, dir))

	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{}, dir)
	testutil.FailErr(t, "create session", err)
	h.SeedProgress(t, ctx, sess.ID)

	submitBatch(t, h, sess, rec, batchConcurrencyUserPrompt)

	raw, err := h.ToolRegistry.Run(ctx, "pack_board", map[string]any{"detail_level": "compact"}, tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "root", Path: dir, IsPrimary: true}},
			ActiveRootID: "r1"},
		Identity: tools.InvocationIdentity{SessionID: sess.ID, ProjectID: sess.ProjectID,
			Agent: "coordinator"},
	})
	testutil.FailErr(t, "pack_board", err)
	var board api.BoardView
	testutil.FailErr(t, "decode pack_board", json.Unmarshal([]byte(raw), &board))
	jobs, err := h.Workers.Queue.ListBySession(ctx, sess.ProjectID, sess.ID, api.WorkerStatusPending)
	testutil.FailErr(t, "pending jobs", err)
	if len(jobs) != 3 || len(board.Workers) != len(jobs) || board.WorkersOmitted != 0 {
		t.Fatalf("pending jobs = %d, board workers = %+v, omitted = %d", len(jobs), board.Workers, board.WorkersOmitted)
	}
	byJob := map[string]api.BoardWorker{}
	for _, worker := range board.Workers {
		byJob[worker.LatestJobID] = worker
	}
	for _, job := range jobs {
		w := byJob[job.ID]
		if w.Name != job.WorkerName || w.AgentType != job.AgentType || w.State != api.WorkerStateWorking {
			t.Fatalf("pending job %+v missing from board workers %+v", job, board.Workers)
		}
	}
}

func writeReadme(t *testing.T, dir string) error {
	t.Helper()
	return os.WriteFile(filepath.Join(dir, "README.md"), []byte("# batch read fixture\n"), 0o644)
}
