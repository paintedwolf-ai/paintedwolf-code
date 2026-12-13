package promptloop

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBuildTurnRequestDropsOptionalPreloadedToolsWhenContextTooSmall(t *testing.T) {
	active := map[string]bool{"verify": true}
	feedbackTakes := 0
	fitCalls := 0
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Policy: registryTestPolicy{metas: []tools.ToolMeta{
				{Name: "command"},
				{Name: "request_tools"},
				{Name: "verify", Deferred: true},
			}},
			LoadedTools: func(string) map[string]bool { return active },
			DropOptionalLoadedTools: func(string) bool {
				if !active["verify"] {
					return false
				}
				delete(active, "verify")
				return true
			},
			BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return history, nil
			},
		},
		Inbox: InboxDeps{
			TakePolicyFeedback: func(context.Context, string) ([]api.Message, error) {
				feedbackTakes++
				return []api.Message{{Role: api.MessageRoleSystem, Content: "policy note"}}, nil
			},
		},
		Model: ModelDeps{
			FitRequest: func(_ context.Context, _ *api.Session, _ []api.Message, req modelcall.CompletionRequest) (modelcall.CompletionRequest, error) {
				fitCalls++
				if slices.Contains(namesOf(req.Tools), "verify") {
					return req, &failure.ProviderContextTooSmallError{ProviderID: "openai-compatible", Model: "unknown", PromptTokens: 33464, CompletionReserve: 3072, MaxContext: 24576}
				}
				return req, nil
			},
		},
	})
	sess := &api.Session{ID: "budget-trim", AgentType: prompts.CoordinatorProfileID, WorkspacePath: "/tmp/repo", Posture: api.SessionPostureBuild}
	history := []api.Message{{Role: api.MessageRoleUser, Content: "inspect"}}
	st := &promptLoopTurnState{}
	turn, err := loop.Model.buildTurnRequest(t.Context(), sess, sess.ID, history, prompts.CoordinatorProfileID, 0, 20, false, st)
	testutil.FailErr(t, "buildTurnRequest after optional tool trim", err)
	if fitCalls != 2 {
		t.Fatalf("FitRequest calls = %d, want 2", fitCalls)
	}
	if feedbackTakes != 1 {
		t.Fatalf("TakePolicyFeedback calls = %d, want 1", feedbackTakes)
	}
	if slices.Contains(namesOf(turn.Req.Tools), "verify") {
		t.Fatalf("optional tool verify remained in %v", namesOf(turn.Req.Tools))
	}
	if !slices.Contains(namesOf(turn.Req.Tools), "request_tools") {
		t.Fatalf("floor tool request_tools missing from %v", namesOf(turn.Req.Tools))
	}

	// When the floor surface itself still exceeds the budget, return the error.
	loop.Model.Deps.FitRequest = func(_ context.Context, _ *api.Session, _ []api.Message, req modelcall.CompletionRequest) (modelcall.CompletionRequest, error) {
		return req, &failure.ProviderContextTooSmallError{ProviderID: "openai-compatible", Model: "unknown", PromptTokens: 30000, CompletionReserve: 3072, MaxContext: 24576}
	}
	var tooSmall *failure.ProviderContextTooSmallError
	if _, err := loop.Model.buildTurnRequest(t.Context(), sess, sess.ID, history, prompts.CoordinatorProfileID, 0, 20, false, &promptLoopTurnState{}); !errors.As(err, &tooSmall) {
		t.Fatalf("err = %v, want ProviderContextTooSmallError", err)
	}
}
