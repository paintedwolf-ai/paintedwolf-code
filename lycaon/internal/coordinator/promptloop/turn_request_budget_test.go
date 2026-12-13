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
	cases := []struct {
		name         string
		durable      map[string]bool
		required     map[string]bool
		wantRetained []string
		wantOmitted  string
	}{
		{
			name:         "empty required set",
			durable:      map[string]bool{"verify": true},
			required:     nil,
			wantRetained: nil,
			wantOmitted:  "verify",
		},
		{
			name:         "nonempty required set",
			durable:      map[string]bool{"web_search": true, "fetch_url": true, "verify": true},
			required:     map[string]bool{"web_search": true, "fetch_url": true},
			wantRetained: []string{"fetch_url", "web_search"},
			wantOmitted:  "verify",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			feedbackTakes := 0
			anchorCalls := 0
			fitCalls := 0
			var procedureOffers [][]string
			loop := NewPromptLoopForTest(PromptLoopDeps{
				Context: ContextDeps{
					Policy: registryTestPolicy{metas: []tools.ToolMeta{
						{Name: "command"},
						{Name: "request_tools"},
						{Name: "web_search", Deferred: true},
						{Name: "fetch_url", Deferred: true},
						{Name: "verify", Deferred: true},
					}},
					LoadedTools:         func(string) map[string]bool { return tc.durable },
					RequiredLoadedTools: func(string) map[string]bool { return tc.required },
					BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
						return history, nil
					},
					ContextSurfaceDeps: ContextSurfaceDeps{
						WebSearchEnabled: func() bool { return true },
						ToolProcedures: func(_ context.Context, _ *api.Session, reader prompts.Reader) (string, error) {
							procedureOffers = append(procedureOffers, slices.Clone(reader.Offered()))
							if slices.Contains(reader.Offered(), tc.wantOmitted) {
								return "verify procedure", nil
							}
							return "bounded procedure", nil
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
						if slices.Contains(namesOf(req.Tools), tc.wantOmitted) {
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
			if len(procedureOffers) != 2 || !slices.Contains(procedureOffers[0], tc.wantOmitted) || slices.Contains(procedureOffers[1], tc.wantOmitted) {
				t.Fatalf("recomputed Reader procedure offers = %v", procedureOffers)
			}
			if slices.Contains(namesOf(turn.Req.Tools), tc.wantOmitted) {
				t.Fatalf("optional tool %s remained in %v", tc.wantOmitted, namesOf(turn.Req.Tools))
			}
			if !slices.Contains(namesOf(turn.Req.Tools), "request_tools") {
				t.Fatalf("floor tool request_tools missing from %v", namesOf(turn.Req.Tools))
			}
			if !slices.Equal(turn.Req.Debug.LoadedTools, tc.wantRetained) {
				t.Fatalf("Debug.LoadedTools = %v, want %v", turn.Req.Debug.LoadedTools, tc.wantRetained)
			}
			for _, name := range tc.wantRetained {
				if !slices.Contains(namesOf(turn.Req.Tools), name) {
					t.Fatalf("required tool %s missing from %v", name, namesOf(turn.Req.Tools))
				}
			}
			if !tc.durable[tc.wantOmitted] {
				t.Fatal("request-local bounded projection mutated durable LoadedTools")
			}

			// Second fit refusal: stops after exactly 2 fit attempts (no 3rd assembly),
			// takes feedback once, triggers 0 content-anchor calls, and leaks no scratch state.
			fitCalls, feedbackTakes, anchorCalls = 0, 0, 0
			loop.Model.Deps.FitRequest = func(_ context.Context, _ *api.Session, _ []api.Message, req modelcall.CompletionRequest) (modelcall.CompletionRequest, error) {
				fitCalls++
				return req, &failure.ProviderContextTooSmallError{ProviderID: "openai-compatible", Model: "unknown", PromptTokens: 30000, CompletionReserve: 3072, MaxContext: 24576}
			}
			failedState := &promptLoopTurnState{}
			var tooSmall *failure.ProviderContextTooSmallError
			if _, err := loop.Model.buildTurnRequest(t.Context(), sess, sess.ID, history, prompts.CoordinatorProfileID, 0, 20, false, failedState); !errors.As(err, &tooSmall) {
				t.Fatalf("err = %v, want ProviderContextTooSmallError", err)
			}
			if fitCalls != 2 {
				t.Fatalf("second fit refusal FitRequest calls = %d, want 2 (no 3rd assembly)", fitCalls)
			}
			if feedbackTakes != 1 {
				t.Fatalf("second fit refusal TakePolicyFeedback calls = %d, want 1", feedbackTakes)
			}
			if anchorCalls != 0 {
				t.Fatalf("second fit refusal EvaluateContentAnchor calls = %d, want 0", anchorCalls)
			}
			if failedState.reader.Fingerprint() != "" || failedState.output.policyCheck != nil {
				t.Fatalf("failed second fit leaked scratch state: reader=%q policyCheck=%v", failedState.reader.Fingerprint(), failedState.output.policyCheck != nil)
			}
			if !tc.durable[tc.wantOmitted] {
				t.Fatal("failed second fit mutated durable LoadedTools")
			}
		})
	}
}
