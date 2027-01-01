package promptloop_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestLoopContinuesAfterTaskEnqueue(t *testing.T) {
	ctx := context.Background()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	if err := store.Transcript.AppendMessages(ctx, sess.ID, api.Message{
		Role: api.MessageRoleUser, Content: "go", CreatedAt: time.Now().UTC(),
	}); err != nil {
		testutil.FailErr(t, "store.AppendMessages failed", err)
	}
	reg := toolstest.NewRegistry()
	reg.Register("task", func(_ context.Context, _ map[string]any, tctx tools.ToolContext) (string, error) {
		tctx.Effects.Out.Dispatch = &api.WorkerDispatch{WorkerID: "job-1"}
		return `{"job_id":"job-1","status":"enqueued"}`, nil
	})
	client := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{
		{
			Pattern: ".*", FollowUpText: "continued",
			ToolCalls: []llm.MockToolCall{{
				ID: "tc1", Name: "task", Args: taskCallArgs("implementer", "work"),
			}},
		},
	}})
	deps := promptloop.StoreDeps(store)
	deps.Context.LoadedTools = workersLoaded
	deps.Model.LLM = client
	deps.Context.Tools = reg
	deps.Context.CoordinatorFrame = investigateCoordinatorContext()
	deps.Projection.UpdateMessage = func(_ context.Context, _, messageID string, msg api.Message) error {
		_, err := storetest.ReplaceMessage(ctx, store.Transcript, sess.ID, messageID, msg)
		return err
	}
	loop := promptloop.NewPromptLoopForTest(deps)
	result, err := loop.Run(ctx, promptloop.PromptRunInput{
		SessionID: sess.ID,
		Session:   sess,
		History:   userHistory("go"),
		ProfileID: "coordinator",
		ToolCtx: tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: sess.ID},
		},
	})
	testutil.FailErr(t, "loop.Run failed", err)
	if result.LastAssistantContent != "continued" || result.TasksDispatchedCount != 1 {
		t.Fatal("loop did not continue after task() enqueue")
	}
	msgs, err := store.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "store.GetMessages failed", err)
	var toolContent string
	for _, msg := range msgs {
		if msg.Role == api.MessageRoleTool && strings.Contains(msg.Content, "job-1") {
			toolContent = msg.Content
		}
	}
	if !strings.Contains(toolContent, `"status":"enqueued"`) {
		t.Fatalf("tool still enqueued, got %q", toolContent)
	}
}

func TestLoopBatchThreeTaskOneTurn(t *testing.T) {
	ctx := context.Background()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)

	reg := toolstest.NewRegistry()
	var taskCalls int
	reg.Register("task", func(_ context.Context, _ map[string]any, tctx tools.ToolContext) (string, error) {
		taskCalls++
		if tctx.Effects.Out != nil {
			tctx.Effects.Out.Dispatch = &api.WorkerDispatch{WorkerID: fmt.Sprintf("job-%d", taskCalls)}
		}
		return fmt.Sprintf(`{"job_id":"job-%d","status":"enqueued"}`, taskCalls), nil
	})
	client := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{
		{
			Pattern: ".*", FollowUpText: "continued",
			ToolCalls: []llm.MockToolCall{
				{ID: "tc1", Name: "task", Args: taskCallArgs("repo-researcher", "a")},
				{ID: "tc2", Name: "task", Args: taskCallArgs("path-explorer", "b")},
				{ID: "tc3", Name: "task", Args: taskCallArgs("implementer", "c")},
			},
		},
	}})
	var toolMsgCount int
	deps := promptloop.StoreDeps(store)
	deps.Context.LoadedTools = workersLoaded
	deps.Model.LLM = client
	deps.Context.Tools = reg
	deps.Context.CoordinatorFrame = investigateCoordinatorContext()
	deps.Projection.UpdateMessage = func(_ context.Context, _, messageID string, msg api.Message) error {
		_, err := storetest.ReplaceMessage(ctx, store.Transcript, sess.ID, messageID, msg)
		return err
	}

	loop := promptloop.NewPromptLoopForTest(deps)
	result, err := loop.Run(ctx, promptloop.PromptRunInput{
		SessionID: sess.ID,
		Session:   sess,
		History:   userHistory("go"),
		ProfileID: "coordinator",
		ToolCtx: tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: sess.ID},
		},
	})
	testutil.FailErr(t, "loop.Run failed", err)
	if result.LastAssistantContent != "continued" {
		t.Fatal("loop did not continue after batch task() enqueue")
	}
	if taskCalls != 3 {
		t.Fatalf("taskCalls = %d want 3", taskCalls)
	}
	msgs, err := store.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "store.GetMessages failed", err)
	for _, msg := range msgs {
		if msg.Role == api.MessageRoleTool && strings.Contains(msg.Content, `"status":"enqueued"`) {
			toolMsgCount++
		}
	}
	if toolMsgCount != 3 {
		t.Fatalf("tool messages = %d want 3", toolMsgCount)
	}
}

func TestLoopBatchTaskAndReadSameTurn(t *testing.T) {
	ctx := context.Background()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)

	reg := toolstest.NewRegistry()
	reg.Register("task", func(_ context.Context, _ map[string]any, tctx tools.ToolContext) (string, error) {
		tctx.Effects.Out.Dispatch = &api.WorkerDispatch{WorkerID: "job-1"}
		return `{"job_id":"job-1","status":"enqueued"}`, nil
	})
	reg.Register("command", func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
		return "file-body", nil
	})
	client := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{
		{
			Pattern: ".*", FollowUpText: "continued",
			ToolCalls: []llm.MockToolCall{
				{ID: "tc1", Name: "task", Args: taskCallArgs("implementer", "work")},
				{ID: "tc2", Name: "command", Args: map[string]any{"command": "cat README.md"}},
			},
		},
	}})
	deps := promptloop.StoreDeps(store)
	deps.Context.LoadedTools = workersLoaded
	deps.Model.LLM = client
	deps.Context.Tools = reg
	deps.Context.CoordinatorFrame = investigateCoordinatorContext()
	deps.Projection.UpdateMessage = func(_ context.Context, _, messageID string, msg api.Message) error {
		_, err := storetest.ReplaceMessage(ctx, store.Transcript, sess.ID, messageID, msg)
		return err
	}
	loop := promptloop.NewPromptLoopForTest(deps)
	result, err := loop.Run(ctx, promptloop.PromptRunInput{
		SessionID:  sess.ID,
		Session:    sess,
		History:    userHistory("go"),
		UserPrompt: "go",
		ProfileID:  "coordinator",
		ToolCtx: tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: sess.ID},
		},
	})
	testutil.FailErr(t, "loop.Run failed", err)
	if result.LastAssistantContent != "continued" || result.TasksDispatchedCount != 1 {
		t.Fatal("loop did not continue after mixed batch")
	}
	msgs, err := store.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "store.GetMessages failed", err)
	var hasTask, hasRead bool
	for _, msg := range msgs {
		if msg.Role != api.MessageRoleTool {
			continue
		}
		if strings.Contains(msg.Content, `"status":"enqueued"`) {
			hasTask = true
		}
		if strings.Contains(msg.Content, "file-body") {
			hasRead = true
		}
	}
	if !hasTask || !hasRead {
		t.Fatalf("expected task+read results, msgs=%+v", msgs)
	}
}

func TestLoopReloadsHistoryAfterToolBatchCompaction(t *testing.T) {
	client := &sequentialLLMClient{completions: []*modelcall.Completion{
		{ToolCalls: []api.ToolCall{{ID: "tc1", Name: "read", Args: map[string]any{"path": "x.go"}}}},
		{Content: "done"},
	}}
	store := storetest.New(t, testdbseed.DefaultProjectID)
	ctx := context.Background()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	reg := toolstest.NewRegistry()
	_ = reg.Register("read", func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
		return "ok", nil
	})
	compactCalls := 0
	deps := promptloop.StoreDeps(store)
	deps.Context.LoadedTools = workersLoaded
	deps.Model.LLM = client
	deps.Context.Policy = &recordingToolPolicy{}
	deps.Context.Tools = reg
	deps.Tools.CompactOversizedToolResults = func(context.Context, string, *api.Session) error {
		compactCalls++
		return nil
	}
	const compactedBody = "compacted-tool-result-replacement"
	deps.Tools.ReloadHistory = func(ctx context.Context, sessionID string, sess *api.Session) ([]api.Message, error) {
		rows, err := store.Transcript.GetMessages(ctx, sessionID)
		if err != nil {
			return nil, err
		}
		out := append([]api.Message(nil), rows...)
		for i := range out {
			if out[i].Role == api.MessageRoleTool {
				out[i].Content = compactedBody
			}
		}
		return out, nil
	}
	loop := promptloop.NewPromptLoopForTest(deps)
	initialHistory := userHistory("go")
	testutil.FailErr(t, "seed user history", store.Transcript.AppendMessages(ctx, sess.ID, initialHistory...))
	result, err := loop.Run(ctx, promptloop.PromptRunInput{
		SessionID: sess.ID,
		Session:   sess,
		History:   initialHistory,
		ProfileID: "coordinator",
		ToolCtx: tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: sess.ID},
		},
	})
	testutil.FailErr(t, "loop.Run failed", err)
	if result.LastAssistantContent != "done" {
		t.Fatalf("content = %q want done", result.LastAssistantContent)
	}
	if compactCalls != 1 {
		t.Fatalf("compact calls = %d want 1 after first tool batch", compactCalls)
	}
	if len(client.requests) < 2 {
		t.Fatalf("recorded model requests = %d, want >= 2", len(client.requests))
	}
	secondMsgs := client.requests[1].Messages
	sawCompacted, sawOriginal, sawUserNeighbor := false, false, false
	for _, m := range secondMsgs {
		if m.Role == api.MessageRoleTool {
			if strings.Contains(m.Content, compactedBody) {
				sawCompacted = true
			}
			if m.Content == "ok" {
				sawOriginal = true
			}
		}
		if m.Role == api.MessageRoleUser && strings.Contains(m.Content, "go") {
			sawUserNeighbor = true
		}
	}
	if !sawCompacted || sawOriginal || !sawUserNeighbor {
		t.Fatalf("second request did not consume compacted tool history with unchanged neighbor: sawCompacted=%v sawOriginal=%v sawUserNeighbor=%v msgs=%+v", sawCompacted, sawOriginal, sawUserNeighbor, secondMsgs)
	}
}
