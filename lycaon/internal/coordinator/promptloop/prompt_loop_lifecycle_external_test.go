package promptloop_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/noticeerr"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSendWithdrawsObsoleteToolProposalAndContinuesSameLoop(t *testing.T) {
	st := storetest.New(t, testdbseed.DefaultProjectID)
	client := &sequentialLLMClient{completions: []*modelcall.Completion{
		{Content: "I will read the old path.", ToolCalls: []api.ToolCall{{ID: "tc-old", Name: "read", Args: map[string]any{"path": "old.go"}}}},
		{Content: "Understood. I will use the new path."},
	}}
	reg := toolstest.NewRegistry()
	toolRan := false
	testutil.FailErr(t, "register read", reg.Register("read", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		toolRan = true
		return "old contents", nil
	}))
	deps := promptloop.StoreDeps(st)
	deps.Model.LLM = client
	deps.Context.Tools = reg
	deps.Context.Policy = &recordingToolPolicy{}
	checks := 0
	deps.Inbox.TakeUserSend = func(context.Context, string) ([]api.Message, error) {
		checks++
		if checks != 2 {
			return nil, nil
		}
		return []api.Message{{
			ID: "send-1", Role: api.MessageRoleUser, Kind: api.MessageKindUserContinuation,
			Origin: api.MessageOriginUser, Visibility: api.MessageVisibilityTranscript,
			Content: "Use new.go instead; do not read old.go.",
		}}, nil
	}
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	result, err := promptloop.NewPromptLoopForTest(deps).Run(t.Context(), promptloop.PromptRunInput{
		SessionID: sess.ID,
		Session:   sess,
		History:   userHistory("Inspect old.go"),
		ProfileID: "coordinator",
	})
	testutil.FailErr(t, "run prompt loop", err)
	if toolRan {
		t.Fatal("obsolete tool proposal ran after the queued message was sent")
	}
	if result.LastAssistantContent != "Understood. I will use the new path." {
		t.Fatalf("last assistant content = %q", result.LastAssistantContent)
	}
	if len(client.requests) != 2 {
		t.Fatalf("model requests = %d want 2", len(client.requests))
	}
	foundContinuation := false
	for _, msg := range client.requests[1].Messages {
		if msg.ID == "send-1" && msg.Content == "Use new.go instead; do not read old.go." {
			foundContinuation = true
		}
	}
	if !foundContinuation {
		t.Fatalf("second model request omitted sent continuation: %+v", client.requests[1].Messages)
	}
	messages, err := st.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read messages", err)
	if len(messages) < 2 || messages[0].DraftStatus != api.DraftStatusWithdrawn {
		t.Fatalf("obsolete assistant proposal was not withdrawn: %+v", messages)
	}
}

func TestLoopStopsOnNoToolCalls(t *testing.T) {
	client := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "done"}}})
	store := storetest.New(t, testdbseed.DefaultProjectID)
	deps := promptloop.StoreDeps(store)
	deps.Model.LLM = client
	deps.Context.Policy = &recordingToolPolicy{}
	loop := promptloop.NewPromptLoopForTest(deps)
	ctx := context.Background()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	result, err := loop.Run(ctx, promptloop.PromptRunInput{
		SessionID: sess.ID,
		Session:   sess,
		History:   userHistory("go"),
		ProfileID: "coordinator",
	})
	testutil.FailErr(t, "loop.Run failed", err)
	if result.LastAssistantContent != "done" {
		t.Fatalf("content = %q want done", result.LastAssistantContent)
	}
	msgs, err := store.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "store.GetMessages failed", err)
	if len(msgs) != 1 {
		t.Fatalf("messages = %d want 1 assistant", len(msgs))
	}
}

func TestLoopWorkflowAbortAfterAssistant(t *testing.T) {
	calls := 0
	store := storetest.New(t, testdbseed.DefaultProjectID)
	reg := toolstest.NewRegistry()
	testutil.FailErr(t, "register read", reg.Register("read", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		return "file content", nil
	}))
	client := &sequentialLLMClient{completions: []*modelcall.Completion{
		{
			Content:   "checking",
			ToolCalls: []api.ToolCall{{ID: "tc1", Name: "read", Args: map[string]any{"path": "a.go"}}},
		},
		{Content: "should not run after abort"},
	}}
	deps := promptloop.StoreDeps(store)
	deps.Model.LLM = client
	deps.Context.Tools = reg
	deps.Context.Policy = &recordingToolPolicy{}
	var closeoutReason promptloop.TurnCloseoutReason
	deps.Closeout.TurnCloseoutNudge = func(_ context.Context, _ *api.Session, _ prompts.Reader, cause promptloop.TurnCloseoutCause) promptloop.HostNudge {
		closeoutReason = cause.Reason
		return promptloop.HostNudge{Content: "summarize"}
	}
	deps.Control.AssertRunnable = func(context.Context, string) error {
		calls++
		if calls > 2 {
			return errors.New("workflow blocked")
		}
		return nil
	}
	loop := promptloop.NewPromptLoopForTest(deps)
	ctx := context.Background()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	_, err = loop.Run(ctx, promptloop.PromptRunInput{
		SessionID: sess.ID,
		Session:   sess,
		History:   userHistory("go"),
		ProfileID: "explore_readonly",
		ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID}},
	})
	testutil.FailErr(t, "loop.Run failed", err)
	if calls != 3 {
		t.Fatalf("AssertRunnable calls = %d, want 3", calls)
	}
	if closeoutReason != promptloop.TurnCloseoutStopped {
		t.Fatalf("closeout reason = %q, want %q", closeoutReason, promptloop.TurnCloseoutStopped)
	}
	if client.idx != 2 {
		t.Fatalf("model calls = %d, want 2 (1 tool turn + 1 stopped closeout)", client.idx)
	}
	msgs, err := store.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "store.GetMessages failed", err)
	toolSaved := false
	for _, msg := range msgs {
		if msg.Role == api.MessageRoleTool && strings.Contains(msg.Content, "file content") {
			toolSaved = true
		}
	}
	if !toolSaved {
		t.Fatalf("expected saved tool result in transcript, got %+v", msgs)
	}
}

// A run that cannot be read was not stopped, whether a batch or the next step
// asks for it: the turn ends with the read as its reason. So it is with the
// tool access of a call, and each call has its result.
func TestLoopReturnsAnUnreadRun(t *testing.T) {
	for asker, reads := range map[string]int{"batch": 1, "next step": 2, "tool access": 9} {
		t.Run(asker, func(t *testing.T) {
			st := storetest.New(t, testdbseed.DefaultProjectID)
			reg := toolstest.NewRegistry()
			testutil.FailErr(t, "register read", reg.Register("read", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
				return "contents", nil
			}))
			client := &sequentialLLMClient{completions: []*modelcall.Completion{
				{ToolCalls: []api.ToolCall{{ID: "call", Name: "read", Args: map[string]any{"path": "a.go"}}}},
				{Content: "Done."},
			}}
			deps := promptloop.StoreDeps(st)
			deps.Model.LLM = client
			deps.Context.Tools = reg
			deps.Context.Policy = &recordingToolPolicy{}
			deps.Control.AssertRunnable = func(context.Context, string) error {
				if reads--; reads < 0 {
					return &noticeerr.UnreadError{Fact: "run", Cause: errors.New("store cannot be read")}
				}
				return nil
			}
			if asker == "tool access" {
				deps.Context.RefreshToolContext = func(context.Context, *api.Session, inject.Machine) (tools.ToolContext, error) {
					return tools.ToolContext{}, &noticeerr.UnreadError{Fact: "workflow of run", Cause: errors.New("store cannot be read")}
				}
			}
			sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			_, err = promptloop.NewPromptLoopForTest(deps).Run(t.Context(), promptloop.PromptRunInput{
				SessionID: sess.ID, Session: sess, History: userHistory("go"), ProfileID: "coordinator",
			})
			var unread *noticeerr.UnreadError
			if !errors.As(err, &unread) || len(client.requests) != 1 {
				t.Fatalf("turn = %v after %d requests", err, len(client.requests))
			}
			messages, err := st.Transcript.GetMessages(t.Context(), sess.ID)
			testutil.FailErr(t, "read transcript", err)
			if !slices.ContainsFunc(messages, func(m api.Message) bool { return m.ToolResult != nil }) {
				t.Fatal("the call has no result")
			}
		})
	}
}
