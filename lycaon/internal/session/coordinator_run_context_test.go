package session_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type stubCoordinatorContext struct {
	ctx wire.CoordinatorRunContext
}

func (s stubCoordinatorContext) BuildCoordinatorTurnFrame(_ context.Context, _ string, _ *wire.Session) (inject.CoordinatorTurnFrame, error) {
	return inject.CoordinatorTurnFrame{RunContext: s.ctx}, nil
}

func TestCoordinatorRunContextDelegatesToBuilder(t *testing.T) {
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(store, session.Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	mgr.SetCoordinatorTurnFrameSource(stubCoordinatorContext{
		ctx: wire.CoordinatorRunContext{WorkflowID: "hotfix-session", CoordinatorBrief: "brief text"},
	})
	ctx := context.Background()
	sess, err := store.Sessions.Create(ctx, wire.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	runCtx, err := mgr.Coordinator.Context.RunContext(ctx, sess.ID)
	testutil.FailErr(t, "mgr.CoordinatorRunContext failed", err)
	if runCtx.WorkflowID != "hotfix-session" || runCtx.CoordinatorBrief != "brief text" {
		t.Fatalf("run context = %+v", runCtx)
	}
}

func TestImplementModeWorkerSummaryUsesCompletionEnvelope(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "implement-envelope.db")

	store := store.NewSQL(sqlDB)
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "traced"}}}))
	mgr := session.NewHost(store, session.Models{Client: rec, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	agents := orchestration.NewMemoryAgentRegistry()
	_ = orchestration.LoadRequiredAgentRegistry(context.Background(), agents)
	mgr.Profiles.SetAgentRegistry(agents)

	wfStore := workflowpersistence.New(sqlDB)
	wfMgr := workflow.NewManager(wfStore, store, nil, nil)
	mgr.SetWorkflowDomains(&session.WorkflowDomains{Runs: wfMgr.Store.Runs, Policy: wfMgr.Policy, Ambient: wfMgr.Ambient, Batch: wfMgr.Batch, Slash: wfMgr.Slash, Requests: wfMgr.Requests, Feedback: wfMgr.Feedback, Transcript: wfMgr.Transcript, Asks: wfMgr.Asks, Fanout: wfMgr.Fanout, Phases: wfMgr.Phases, Reports: wfMgr.Reports, Recovery: wfMgr.Recovery, Cleanup: wfMgr})

	ctx := context.Background()
	dir := t.TempDir()

	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	sess, err := store.Sessions.Create(ctx, wire.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	child, err := store.Sessions.CreateChild(ctx, sess, wire.SpawnChildRequest{AgentType: "implementer", Prompt: "build"})
	testutil.FailErr(t, "store.CreateChild failed", err)
	jobID, err := worker.NewSQLServices(sqlDB, 1).Queue.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, wire.WorkerTask{
		Prompt: "build", Brief: "build", ParentSessionID: sess.ID, ChildSessionID: child.ID,
		ProjectID: testdbseed.DefaultProjectID, WorkspacePath: dir, WorkerFolders: wire.WorkerFolders{WorkspaceRoot: dir},
		AgentType: "implementer",
	})
	testutil.FailErr(t, "enqueue worker job", err)
	childMsgs := []wire.Message{
		{
			Role:      wire.MessageRoleAssistant,
			WorkerID:  jobID,
			ToolCalls: []wire.ToolCall{{ID: "tc1", Name: "write", Args: map[string]any{"path": "game.py"}}},
		},
		{Role: wire.MessageRoleTool, WorkerID: jobID, Content: "Wrote game.py", ToolResult: &wire.ToolResult{ToolCallID: "tc1", Outcome: wire.ToolResultOutcomeCompleted}},
	}
	handle, _, err := store.Evidence.CommitEvidenceToolOutput(ctx, child.ID, sess.WorkspacePath, "write", map[string]any{"path": "game.py"}, evidence.ToolOutput{Body: "Wrote game.py"}, "", nil)
	testutil.FailErr(t, "CommitEvidenceToolResult", err)
	childMsgs[1].EvidenceHandles = []string{handle}
	for i, msg := range childMsgs {
		msg.ID = fmt.Sprintf("m-%d", i)
		if err := store.Transcript.AppendMessages(ctx, child.ID, msg); err != nil {
			testutil.FailErr(t, "store.AppendMessages failed", err)
		}
	}
	status, err := mgr.Workers.Summaries.Append(ctx, sess.ID, workeroutcomes.SummaryInput{
		Summary:        "Created game.py",
		Report:         workercompletion.WorkerCompletionReport{Brief: "Created game.py", LegStatus: "complete", FilesModified: []string{"game.py"}},
		JobID:          jobID,
		AgentType:      orchestration.ProfileImplementer,
		ChildSessionID: child.ID,
		Status:         "complete",
		CompletedAt: func() *time.Time {
			now := time.Now().UTC()
			return &now
		}(),
	})
	testutil.FailErr(t, "mgr.AppendWorkerSummary failed", err)
	if status != "complete" {
		t.Fatalf("status = %q", status)
	}
	msgs, err := store.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "store.GetMessages failed", err)
	if len(msgs) != 3 || msgs[1].Role != wire.MessageRoleTool || msgs[1].WorkerSummary != nil ||
		msgs[2].Role != wire.MessageRoleUser || msgs[2].Origin != wire.MessageOriginHost || msgs[2].WorkerSummary == nil {
		t.Fatalf("messages = %+v want task call/tool dispatch + host worker_summary", msgs)
	}
	if msgs[2].WorkerSummary.WorkerID != jobID {
		t.Fatalf("worker_summary.job_id = %q want %s", msgs[2].WorkerSummary.WorkerID, jobID)
	}
	if !strings.Contains(msgs[2].Content, `<task `) || strings.Contains(msgs[2].Content, jobID) {
		t.Fatalf("content = %q want the completion envelope as the model-facing body", msgs[2].Content)
	}
	toolEnvelope := msgs[2].WorkerSummary.Envelope
	if strings.Contains(toolEnvelope, jobID) || !strings.Contains(toolEnvelope, `state="complete"`) {
		t.Fatalf("tool envelope = %q", toolEnvelope)
	}
	page, err := mgr.Runner.Transcript.GetTranscriptPage(ctx, sess.ID, wire.TranscriptPageQuery{Limit: 10})
	testutil.FailErr(t, "GetTranscriptPage", err)
	var projectedSummary *wire.WorkerSummaryMeta
	for _, msg := range page.Messages {
		if msg.ID == msgs[1].ID {
			projectedSummary = msg.WorkerSummary
		}
	}
	if projectedSummary == nil || projectedSummary.WorkerID != jobID || !strings.Contains(projectedSummary.Envelope, `state="complete"`) {
		t.Fatalf("projected dispatch summary = %+v want complete envelope for %s", projectedSummary, jobID)
	}
}

func TestAppendWorkerSummaryFinalizesEnqueuedTaskTool(t *testing.T) {
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(store, session.Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	ctx := context.Background()

	parent, err := store.Sessions.Create(ctx, wire.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	child, err := store.Sessions.CreateChild(ctx, parent, wire.SpawnChildRequest{AgentType: orchestration.ProfileImplementer})
	testutil.FailErr(t, "create child", err)
	if err := store.Transcript.AppendMessages(ctx, parent.ID,
		wire.Message{ID: "a1", Role: wire.MessageRoleAssistant, ToolCalls: []wire.ToolCall{{ID: "tc1", Name: "task"}}},
		wire.Message{
			ID: "t1", Role: wire.MessageRoleTool, Content: `{"job_id":"job-9","status":"enqueued"}`,
			ToolResult: &wire.ToolResult{
				Tool: "task", ToolCallID: "tc1", AssistantMessageID: "a1",
				Dispatch: &wire.WorkerDispatch{WorkerID: "job-9"},
				Content:  `{"job_id":"job-9","status":"enqueued"}`,
			},
		},
	); err != nil {
		testutil.FailErr(t, "store.AppendMessages failed", err)
	}
	testdbseed.InsertWorkerJob(t, store.DB(), "job-9", child.ID)
	_, err = mgr.Workers.Summaries.Append(ctx, parent.ID, workeroutcomes.SummaryInput{
		Summary:        "done",
		Report:         workercompletion.WorkerCompletionReport{Brief: "done", LegStatus: "complete"},
		JobID:          "job-9",
		ChildSessionID: child.ID,
		AgentType:      orchestration.ProfileImplementer,
		Status:         "complete",
	})
	testutil.FailErr(t, "mgr.AppendWorkerSummary failed", err)
	msgs, err := store.Transcript.GetMessages(ctx, parent.ID)
	testutil.FailErr(t, "store.GetMessages failed", err)
	var dispatchMsg, summaryMsg *wire.Message
	for i := range msgs {
		switch {
		case msgs[i].ID == "t1":
			dispatchMsg = &msgs[i]
		case msgs[i].Role == wire.MessageRoleUser && msgs[i].Origin == wire.MessageOriginHost && msgs[i].WorkerSummary != nil:
			summaryMsg = &msgs[i]
		}
	}
	if dispatchMsg == nil || dispatchMsg.Content != `{"job_id":"job-9","status":"enqueued"}` || dispatchMsg.WorkerSummary != nil {
		t.Fatalf("dispatch tool row mutated: %+v", dispatchMsg)
	}
	if summaryMsg == nil || !strings.Contains(summaryMsg.Content, `state="complete"`) {
		t.Fatalf("host worker summary must carry the completion envelope, got %+v", summaryMsg)
	}
	envelope := summaryMsg.WorkerSummary.Envelope
	if strings.Contains(envelope, "job-9") || !strings.Contains(envelope, `state="complete"`) {
		t.Fatalf("worker_summary.envelope = %q want a complete envelope without the job", envelope)
	}
	page, err := mgr.Runner.Transcript.GetTranscriptPage(ctx, parent.ID, wire.TranscriptPageQuery{Limit: 10})
	testutil.FailErr(t, "GetTranscriptPage", err)
	var projected *wire.WorkerSummaryMeta
	for _, msg := range page.Messages {
		if msg.ID == "t1" {
			projected = msg.WorkerSummary
		}
	}
	if projected == nil || !strings.Contains(projected.Envelope, `state="complete"`) {
		t.Fatalf("projected t1 worker_summary = %+v want complete envelope", projected)
	}
}
