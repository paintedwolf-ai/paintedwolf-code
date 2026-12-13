package promptloop

import (
	"context"
	"errors"
	"slices"
	"strings"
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

func countContent(messages []api.Message, content string) int {
	n := 0
	for _, msg := range messages {
		if msg.Content == content {
			n++
		}
	}
	return n
}

func observationContains(obs oar.ContentObservation, needle string) bool {
	for _, seg := range obs.Segments {
		if strings.Contains(seg.Content, needle) {
			return true
		}
	}
	return false
}

func TestBuildTurnRequestBoundsOptionalToolsWithoutMutatingDurableState(t *testing.T) {
	cases := []struct {
		name         string
		durable      map[string]bool
		required     map[string]bool
		constrain    bool
		wantRetained []string
		wantOmitted  string
		wantProcText string
	}{
		{
			name:         "ordinary projection delivers same-request advisory",
			durable:      map[string]bool{"verify": true},
			required:     nil,
			constrain:    false,
			wantRetained: []string{"verify"},
			wantProcText: "verify procedure",
		},
		{
			name:         "constrained empty required set",
			durable:      map[string]bool{"verify": true},
			required:     nil,
			constrain:    true,
			wantRetained: nil,
			wantOmitted:  "verify",
			wantProcText: "bounded procedure",
		},
		{
			name:         "constrained nonempty required set",
			durable:      map[string]bool{"web_search": true, "fetch_url": true, "verify": true},
			required:     map[string]bool{"web_search": true, "fetch_url": true},
			constrain:    true,
			wantRetained: []string{"fetch_url", "web_search"},
			wantOmitted:  "verify",
			wantProcText: "bounded procedure",
		},
	}

	const advisoryText = "Code: DELIVERY_PROBE\nCarry this boundary observation forward"

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var inbox []api.Message
			var order []string
			feedbackTakes := 0
			anchorCalls := 0
			fitCalls := 0
			policySawAdvisory := 0
			finalFitSawAdvisory := false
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
						PrepareAgentPolicy: func(_ context.Context, _ *api.Session, messages []api.Message) (tools.AgentPolicyBinding, error) {
							if countContent(messages, advisoryText) == 1 {
								policySawAdvisory++
							}
							return func([]api.Message) tools.AgentPolicyCheck {
								return nil
							}, nil
						},
						ToolProcedures: func(_ context.Context, _ *api.Session, reader prompts.Reader) (string, error) {
							procedureOffers = append(procedureOffers, slices.Clone(reader.Offered()))
							if slices.Contains(reader.Offered(), "verify") {
								return "verify procedure", nil
							}
							return "bounded procedure", nil
						},
					},
				},
				Inbox: InboxDeps{
					TakePolicyFeedback: func(context.Context, string) ([]api.Message, error) {
						order = append(order, "take")
						feedbackTakes++
						out := slices.Clone(inbox)
						inbox = nil
						return out, nil
					},
				},
				Closeout: CloseoutDeps{
					EvaluateContentAnchor: func(_ context.Context, _ *api.Session, _ string, obs oar.ContentObservation, _ string, _ map[string]any) (*guidance.Refusal, bool) {
						order = append(order, "evaluate")
						anchorCalls++
						// Emit the advisory only when the actual outbound projection's text is observed.
						if observationContains(obs, tc.wantProcText) {
							inbox = append(inbox, api.Message{Role: api.MessageRoleSystem, Content: advisoryText})
						}
						return nil, false
					},
				},
				Model: ModelDeps{
					FitRequest: func(_ context.Context, _ *api.Session, _ []api.Message, req modelcall.CompletionRequest) (modelcall.CompletionRequest, error) {
						fitCalls++
						finalFitSawAdvisory = countContent(req.Messages, advisoryText) == 1
						if tc.constrain && slices.Contains(namesOf(req.Tools), tc.wantOmitted) {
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
			testutil.FailErr(t, "buildTurnRequest", err)
			if !slices.Equal(order, []string{"evaluate", "take"}) {
				t.Fatalf("advisory order = %v, want [evaluate take]", order)
			}
			if feedbackTakes != 1 || anchorCalls != 1 {
				t.Fatalf("feedbackTakes=%d anchorCalls=%d, want 1 and 1", feedbackTakes, anchorCalls)
			}
			if policySawAdvisory != 1 || !finalFitSawAdvisory {
				t.Fatalf("advisory delivery to policy/final fit = %d/%v, want 1/true", policySawAdvisory, finalFitSawAdvisory)
			}
			if got := countContent(turn.Req.Messages, advisoryText); got != 1 {
				t.Fatalf("advisory count in final request = %d, want 1", got)
			}
			if got := countContent(st.history, advisoryText); got != 1 {
				t.Fatalf("advisory count in persisted turn history = %d, want 1", got)
			}
			if !slices.Equal(turn.Req.Debug.LoadedTools, tc.wantRetained) {
				t.Fatalf("Debug.LoadedTools = %v, want %v", turn.Req.Debug.LoadedTools, tc.wantRetained)
			}
			if tc.constrain {
				if fitCalls != 2 {
					t.Fatalf("FitRequest calls = %d, want 2 (preflight + final with feedback)", fitCalls)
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
				if !tc.durable[tc.wantOmitted] {
					t.Fatal("request-local bounded projection mutated durable LoadedTools")
				}
			}

			if !tc.constrain {
				return
			}
			// Bounded-only content triggers refusal at content.input: stops before TakePolicyFeedback
			// and final FitRequest (only preflight FitRequest ran), with no dispatch and no leaked state.
			fitCalls, feedbackTakes, anchorCalls = 0, 0, 0
			loop.Closeout.Deps.EvaluateContentAnchor = func(_ context.Context, _ *api.Session, _ string, obs oar.ContentObservation, _ string, _ map[string]any) (*guidance.Refusal, bool) {
				anchorCalls++
				if observationContains(obs, "bounded procedure") {
					return &guidance.Refusal{Body: "bounded-only content refused"}, true
				}
				return nil, false
			}
			refusedState := &promptLoopTurnState{}
			if _, err := loop.Model.buildTurnRequest(t.Context(), sess, sess.ID, history, prompts.CoordinatorProfileID, 0, 20, false, refusedState); err == nil {
				t.Fatal("expected refusal for bounded-only content")
			}
			if anchorCalls != 1 || feedbackTakes != 0 || fitCalls != 1 {
				t.Fatalf("bounded-only refusal counts: anchor=%d take=%d fit=%d, want 1/0/1 (preflight only)", anchorCalls, feedbackTakes, fitCalls)
			}
			if refusedState.reader.Fingerprint() != "" || refusedState.output.policyCheck != nil {
				t.Fatalf("bounded-only refusal leaked scratch state: reader=%q policyCheck=%v", refusedState.reader.Fingerprint(), refusedState.output.policyCheck != nil)
			}

			// Second fit refusal: preflight + final fit fail (no 3rd assembly),
			// evaluates and takes feedback once, and leaks no reader/policy scratch state.
			fitCalls, feedbackTakes, anchorCalls = 0, 0, 0
			order = nil
			inbox = nil
			loop.Closeout.Deps.EvaluateContentAnchor = func(_ context.Context, _ *api.Session, _ string, obs oar.ContentObservation, _ string, _ map[string]any) (*guidance.Refusal, bool) {
				order = append(order, "evaluate")
				anchorCalls++
				if observationContains(obs, "bounded procedure") {
					inbox = append(inbox, api.Message{Role: api.MessageRoleSystem, Content: advisoryText})
				}
				return nil, false
			}
			loop.Model.Deps.FitRequest = func(_ context.Context, _ *api.Session, _ []api.Message, req modelcall.CompletionRequest) (modelcall.CompletionRequest, error) {
				fitCalls++
				return req, &failure.ProviderContextTooSmallError{ProviderID: "openai-compatible", Model: "unknown", PromptTokens: 30000, CompletionReserve: 3072, MaxContext: 24576}
			}
			failedState := &promptLoopTurnState{}
			var tooSmall *failure.ProviderContextTooSmallError
			if _, err := loop.Model.buildTurnRequest(t.Context(), sess, sess.ID, history, prompts.CoordinatorProfileID, 0, 20, false, failedState); !errors.As(err, &tooSmall) {
				t.Fatalf("err = %v, want ProviderContextTooSmallError", err)
			}
			if fitCalls != 2 || anchorCalls != 1 || feedbackTakes != 1 || !slices.Equal(order, []string{"evaluate", "take"}) {
				t.Fatalf("second fit refusal counts: fit=%d anchor=%d take=%d order=%v", fitCalls, anchorCalls, feedbackTakes, order)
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
