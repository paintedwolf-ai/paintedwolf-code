package promptloop

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBuildTurnRequestBoundsOptionalToolsWithoutMutatingDurableState(t *testing.T) {
	durable := map[string]bool{"verify": true}
	feedbackTakes := 0
	anchorCalls := 0
	fitCalls := 0
	var procedureOffers [][]string
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Policy: registryTestPolicy{metas: []tools.ToolMeta{
				{Name: "command"},
				{Name: "request_tools"},
				{Name: "verify", Deferred: true},
			}},
			LoadedTools:         func(string) map[string]bool { return durable },
			RequiredLoadedTools: func(string) map[string]bool { return nil },
			BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return history, nil
			},
			ContextSurfaceDeps: ContextSurfaceDeps{
				ToolProcedures: func(_ context.Context, _ *api.Session, reader prompts.Reader) (string, error) {
					procedureOffers = append(procedureOffers, slices.Clone(reader.Offered()))
					if slices.Contains(reader.Offered(), "verify") {
						return "verify procedure", nil
					}
					return "floor procedure", nil
				},
			},
		},
		Inbox: InboxDeps{
			TakePolicyFeedback: func(context.Context, string) ([]api.Message, error) {
				feedbackTakes++
				return []api.Message{{Role: api.MessageRoleSystem, Content: "policy note"}}, nil
			},
		},
		Closeout: CloseoutDeps{
			EvaluateContentAnchor: func(_ context.Context, _ *api.Session, _ string, _ oar.ContentObservation, _ string, _ map[string]any) (*guidance.Refusal, bool) {
				anchorCalls++
				return nil, false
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
	testutil.FailErr(t, "buildTurnRequest after bounded projection", err)
	if fitCalls != 2 {
		t.Fatalf("FitRequest calls = %d, want 2", fitCalls)
	}
	if feedbackTakes != 1 {
		t.Fatalf("TakePolicyFeedback calls = %d, want 1", feedbackTakes)
	}
	if anchorCalls != 1 {
		t.Fatalf("EvaluateContentAnchor calls = %d, want 1 (only on final fitted request)", anchorCalls)
	}
	if len(procedureOffers) != 2 || !slices.Contains(procedureOffers[0], "verify") || slices.Contains(procedureOffers[1], "verify") {
		t.Fatalf("recomputed Reader procedure offers = %v", procedureOffers)
	}
	if slices.Contains(namesOf(turn.Req.Tools), "verify") {
		t.Fatalf("optional tool verify remained in %v", namesOf(turn.Req.Tools))
	}
	if !slices.Contains(namesOf(turn.Req.Tools), "request_tools") {
		t.Fatalf("floor tool request_tools missing from %v", namesOf(turn.Req.Tools))
	}
	if !durable["verify"] {
		t.Fatal("request-local bounded projection mutated durable LoadedTools")
	}

	// When the second fit also fails, return the error without mutating durable state
	// and without invoking content-anchor evaluation on the rejected request.
	anchorCalls = 0
	loop.Model.Deps.FitRequest = func(_ context.Context, _ *api.Session, _ []api.Message, req modelcall.CompletionRequest) (modelcall.CompletionRequest, error) {
		return req, &failure.ProviderContextTooSmallError{ProviderID: "openai-compatible", Model: "unknown", PromptTokens: 30000, CompletionReserve: 3072, MaxContext: 24576}
	}
	var tooSmall *failure.ProviderContextTooSmallError
	if _, err := loop.Model.buildTurnRequest(t.Context(), sess, sess.ID, history, prompts.CoordinatorProfileID, 0, 20, false, &promptLoopTurnState{}); !errors.As(err, &tooSmall) {
		t.Fatalf("err = %v, want ProviderContextTooSmallError", err)
	}
	if anchorCalls != 0 {
		t.Fatalf("EvaluateContentAnchor calls on failed fit = %d, want 0", anchorCalls)
	}
	if !durable["verify"] {
		t.Fatal("failed second fit mutated durable LoadedTools")
	}
}
