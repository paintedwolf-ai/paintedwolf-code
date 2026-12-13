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

const testAdvisoryText = "Code: DELIVERY_PROBE\nCarry this boundary observation forward"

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

type budgetTestCase struct {
	name         string
	durable      map[string]bool
	required     map[string]bool
	constrain    bool
	wantRetained []string
	wantOmitted  string
	wantProcText string
}

type budgetTestFixture struct {
	loop                *PromptLoop
	sess                *api.Session
	history             []api.Message
	inbox               []api.Message
	order               []string
	feedbackTakes       int
	anchorCalls         int
	fitCalls            int
	policySawAdvisory   int
	finalFitSawAdvisory bool
	procedureOffers     [][]string
}

func newBudgetTestFixture(tc budgetTestCase) *budgetTestFixture {
	f := &budgetTestFixture{
		sess:    &api.Session{ID: "budget-trim", AgentType: prompts.CoordinatorProfileID, WorkspacePath: "/tmp/repo", Posture: api.SessionPostureBuild},
		history: []api.Message{{Role: api.MessageRoleUser, Content: "inspect"}},
	}
	f.loop = NewPromptLoopForTest(PromptLoopDeps{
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
					if countContent(messages, testAdvisoryText) == 1 {
						f.policySawAdvisory++
					}
					return func([]api.Message) tools.AgentPolicyCheck { return nil }, nil
				},
				ToolProcedures: func(_ context.Context, _ *api.Session, reader prompts.Reader) (string, error) {
					f.procedureOffers = append(f.procedureOffers, slices.Clone(reader.Offered()))
					if slices.Contains(reader.Offered(), "verify") {
						return "verify procedure", nil
					}
					return "bounded procedure", nil
				},
			},
		},
		Inbox: InboxDeps{
			TakePolicyFeedback: func(context.Context, string) ([]api.Message, error) {
				f.order = append(f.order, "take")
				f.feedbackTakes++
				out := slices.Clone(f.inbox)
				f.inbox = nil
				return out, nil
			},
		},
		Closeout: CloseoutDeps{
			EvaluateContentAnchor: func(_ context.Context, _ *api.Session, _ string, obs oar.ContentObservation, _ string, _ map[string]any) (*guidance.Refusal, bool) {
				f.order = append(f.order, "evaluate")
				f.anchorCalls++
				if observationContains(obs, tc.wantProcText) {
					f.inbox = append(f.inbox, api.Message{Role: api.MessageRoleSystem, Content: testAdvisoryText})
				}
				return nil, false
			},
		},
		Model: ModelDeps{
			FitRequest: func(_ context.Context, _ *api.Session, _ []api.Message, req modelcall.CompletionRequest) (modelcall.CompletionRequest, error) {
				f.fitCalls++
				f.finalFitSawAdvisory = countContent(req.Messages, testAdvisoryText) == 1
				if tc.constrain && slices.Contains(namesOf(req.Tools), tc.wantOmitted) {
					return req, &failure.ProviderContextTooSmallError{ProviderID: "openai-compatible", Model: "unknown", PromptTokens: 33464, CompletionReserve: 3072, MaxContext: 24576}
				}
				return req, nil
			},
		},
	})
	return f
}

func TestBuildTurnRequestBoundsOptionalToolsWithoutMutatingDurableState(t *testing.T) {
	cases := []budgetTestCase{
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
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newBudgetTestFixture(tc)
			st := &promptLoopTurnState{}
			turn, err := f.loop.Model.buildTurnRequest(t.Context(), f.sess, f.sess.ID, f.history, prompts.CoordinatorProfileID, 0, 20, false, st)
			testutil.FailErr(t, "buildTurnRequest", err)
			if !slices.Equal(f.order, []string{"evaluate", "take"}) {
				t.Fatalf("advisory order = %v, want [evaluate take]", f.order)
			}
			if f.feedbackTakes != 1 || f.anchorCalls != 1 || f.policySawAdvisory != 1 || !f.finalFitSawAdvisory {
				t.Fatalf("advisory delivery: take=%d anchor=%d policy=%d finalFit=%v", f.feedbackTakes, f.anchorCalls, f.policySawAdvisory, f.finalFitSawAdvisory)
			}
			if countContent(turn.Req.Messages, testAdvisoryText) != 1 || countContent(st.history, testAdvisoryText) != 1 {
				t.Fatalf("advisory count in request/history = %d/%d, want 1/1", countContent(turn.Req.Messages, testAdvisoryText), countContent(st.history, testAdvisoryText))
			}
			if !slices.Equal(turn.Req.Debug.LoadedTools, tc.wantRetained) {
				t.Fatalf("Debug.LoadedTools = %v, want %v", turn.Req.Debug.LoadedTools, tc.wantRetained)
			}
			if !tc.constrain {
				return
			}
			if f.fitCalls != 2 || len(f.procedureOffers) != 2 || !slices.Contains(f.procedureOffers[0], tc.wantOmitted) || slices.Contains(f.procedureOffers[1], tc.wantOmitted) {
				t.Fatalf("bounded projection: fitCalls=%d offers=%v", f.fitCalls, f.procedureOffers)
			}
			if slices.Contains(namesOf(turn.Req.Tools), tc.wantOmitted) || !slices.Contains(namesOf(turn.Req.Tools), "request_tools") || !tc.durable[tc.wantOmitted] {
				t.Fatalf("tools=%v durable=%v", namesOf(turn.Req.Tools), tc.durable)
			}
		})
	}
}

func TestBuildTurnRequestBoundedRefusalsLeaveNoSideEffects(t *testing.T) {
	tc := budgetTestCase{
		name:         "constrained empty required set",
		durable:      map[string]bool{"verify": true},
		required:     nil,
		constrain:    true,
		wantOmitted:  "verify",
		wantProcText: "bounded procedure",
	}

	t.Run("bounded-only content refused before feedback or final fit", func(t *testing.T) {
		f := newBudgetTestFixture(tc)
		f.loop.Closeout.Deps.EvaluateContentAnchor = func(_ context.Context, _ *api.Session, _ string, obs oar.ContentObservation, _ string, _ map[string]any) (*guidance.Refusal, bool) {
			f.anchorCalls++
			if observationContains(obs, "bounded procedure") {
				return &guidance.Refusal{Body: "bounded-only content refused"}, true
			}
			return nil, false
		}
		refusedState := &promptLoopTurnState{}
		if _, err := f.loop.Model.buildTurnRequest(t.Context(), f.sess, f.sess.ID, f.history, prompts.CoordinatorProfileID, 0, 20, false, refusedState); err == nil {
			t.Fatal("expected refusal for bounded-only content")
		}
		if f.anchorCalls != 1 || f.feedbackTakes != 0 || f.fitCalls != 1 {
			t.Fatalf("bounded-only refusal counts: anchor=%d take=%d fit=%d, want 1/0/1", f.anchorCalls, f.feedbackTakes, f.fitCalls)
		}
		if refusedState.reader.Fingerprint() != "" || refusedState.output.policyCheck != nil || !tc.durable[tc.wantOmitted] {
			t.Fatalf("bounded-only refusal leaked state: reader=%q policyCheck=%v durable=%v", refusedState.reader.Fingerprint(), refusedState.output.policyCheck != nil, tc.durable)
		}
	})

	t.Run("second fit refusal stops without third assembly or leaked state", func(t *testing.T) {
		f := newBudgetTestFixture(tc)
		f.loop.Model.Deps.FitRequest = func(_ context.Context, _ *api.Session, _ []api.Message, req modelcall.CompletionRequest) (modelcall.CompletionRequest, error) {
			f.fitCalls++
			return req, &failure.ProviderContextTooSmallError{ProviderID: "openai-compatible", Model: "unknown", PromptTokens: 30000, CompletionReserve: 3072, MaxContext: 24576}
		}
		failedState := &promptLoopTurnState{}
		var tooSmall *failure.ProviderContextTooSmallError
		if _, err := f.loop.Model.buildTurnRequest(t.Context(), f.sess, f.sess.ID, f.history, prompts.CoordinatorProfileID, 0, 20, false, failedState); !errors.As(err, &tooSmall) {
			t.Fatalf("err = %v, want ProviderContextTooSmallError", err)
		}
		if f.fitCalls != 2 || f.anchorCalls != 1 || f.feedbackTakes != 1 || !slices.Equal(f.order, []string{"evaluate", "take"}) {
			t.Fatalf("second fit refusal counts: fit=%d anchor=%d take=%d order=%v", f.fitCalls, f.anchorCalls, f.feedbackTakes, f.order)
		}
		if failedState.reader.Fingerprint() != "" || failedState.output.policyCheck != nil || !tc.durable[tc.wantOmitted] {
			t.Fatalf("second fit refusal leaked state: reader=%q policyCheck=%v durable=%v", failedState.reader.Fingerprint(), failedState.output.policyCheck != nil, tc.durable)
		}
	})
}
