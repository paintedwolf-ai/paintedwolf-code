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
	"github.com/lycaon/lycaon/internal/llm"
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
			Content: "The workers are dispatched.",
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

func requireBatchWait(t *testing.T, h *wiring.Harness, sess *api.Session, rec *llmtest.RecordingClient, msgs []api.Message, roles ...string) []api.WorkerTask {
	t.Helper()
	if got := len(rec.AllRequests()); got != 2 {
		t.Fatalf("coordinator requests = %d, want batch then wait", got)
	}
	lease, ok, err := (&await.Store{DB: h.DB}).ForSession(t.Context(), sess.ID)
	testutil.FailErr(t, "wait lease", err)
	if !ok || lease.SessionID != sess.ID || lease.ToolCallID != "await-workers" || len(lease.Conditions) != 1 || lease.Conditions[0].Kind != "all_workers_idle" {
		t.Fatalf("coordinator wait = %+v", lease)
	}
	sleep, armed := h.Sessions.Manager.Runner.Coordinator.CoordinatorLoop().Waits.ActiveSleepRecord(sess.ID)
	if !armed || sleep.LeaseID != lease.ID || sleep.ToolCallID != lease.ToolCallID {
		t.Fatalf("coordinator sleep = %+v, want armed lease %s", sleep, lease.ID)
	}
	jobs, err := h.Workers.Queue.ListBySession(t.Context(), sess.ProjectID, sess.ID, api.WorkerStatusPending)
	testutil.FailErr(t, "pending jobs", err)
	if len(jobs) != len(roles) {
		t.Fatalf("pending jobs = %d, want %d", len(jobs), len(roles))
	}
	requireDispatches(t, msgs, jobs, 0)
	byCall := map[string]string{}
	for _, job := range jobs {
		if job.ParentSessionID != lease.SessionID || job.ID == "" {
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

func batchOverCapTaskMock() *llm.MockProvider {
	cap := spawn.MaxInFlightTaskWorkers
	calls := make([]llm.MockToolCall, 0, cap+1)
	agents := []string{"repo-researcher", "path-explorer", "implementer", "code-reviewer", "web-researcher", "security-reviewer"}
	for i := 0; i < cap+1; i++ {
		calls = append(calls, llm.MockToolCall{
			ID:   fmt.Sprintf("tc%d", i+1),
			Name: "task",
			Args: wiring.TaskToolArgs(agents[i%len(agents)], fmt.Sprintf("leg %d", i+1)),
		})
	}
	return llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{
		{Pattern: "^BATCH_OVER_CAP", ToolCalls: calls},
	}})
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

	if _, err := h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, batchConcurrencyUserPrompt); err != nil {
		testutil.FailErr(t, "Prompt", err)
	}

	msgs, err := h.Sessions.Manager.Runner.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "GetMessages", err)
	jobs := requireBatchWait(t, h, sess, rec, msgs, "repo-researcher", "path-explorer", "implementer")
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

	if _, err := h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "BATCH_TASK_AND_READ"); err != nil {
		testutil.FailErr(t, "Prompt", err)
	}

	msgs, err := h.Sessions.Manager.Runner.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "GetMessages", err)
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

	requireBatchWait(t, h, sess, rec, msgs, "path-explorer")
}

func TestCoordinatorBatchOverCapRejectedInSameTurnE2E(t *testing.T) {
	h := wiring.BuildForTest(t, wiring.WithLLMClient(batchOverCapTaskMock()))
	ctx := context.Background()
	dir := t.TempDir()
	testutil.FailErr(t, "write README", writeReadme(t, dir))

	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{}, dir)
	testutil.FailErr(t, "create session", err)
	h.SeedProgress(t, ctx, sess.ID)

	if _, err := h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "BATCH_OVER_CAP"); err != nil {
		testutil.FailErr(t, "Prompt", err)
	}

	msgs, err := h.Sessions.Manager.Runner.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "GetMessages", err)
	inFlight, err := h.Workers.Queue.ListBySession(ctx, sess.ProjectID, sess.ID, api.WorkerStatusPending, api.WorkerStatusRunning)
	testutil.FailErr(t, "ListBySession", err)
	if len(inFlight) != spawn.MaxInFlightTaskWorkers {
		t.Fatalf("queue in-flight = %d want cap %d", len(inFlight), spawn.MaxInFlightTaskWorkers)
	}
	requireDispatches(t, msgs, inFlight, 1)
}

func TestCoordinatorPackBoardShowsInFlightRosterE2E(t *testing.T) {
	h := wiring.BuildForTest(t, wiring.WithLLMClient(batchThreeTaskMock()))
	ctx := context.Background()
	dir := t.TempDir()
	testutil.FailErr(t, "write README", writeReadme(t, dir))

	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{}, dir)
	testutil.FailErr(t, "create session", err)
	h.SeedProgress(t, ctx, sess.ID)

	if _, err := h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, batchConcurrencyUserPrompt); err != nil {
		testutil.FailErr(t, "Prompt", err)
	}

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
