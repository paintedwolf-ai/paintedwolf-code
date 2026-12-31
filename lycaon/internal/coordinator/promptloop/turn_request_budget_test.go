package promptloop

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/history"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"reflect"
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
	previewCalls        int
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
				{Name: "source_history", Deferred: true},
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
					if slices.Contains(reader.Offered(), "source_history") {
						return "history procedure", nil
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
			PreviewFitRequest: func(_ context.Context, _ *api.Session, _ []api.Message, req modelcall.CompletionRequest) error {
				f.previewCalls++
				if tc.constrain && slices.Contains(namesOf(req.Tools), tc.wantOmitted) {
					return &failure.ProviderContextTooSmallError{ProviderID: "openai-compatible", Model: "unknown", PromptTokens: 33464, CompletionReserve: 3072, MaxContext: 24576}
				}
				return nil
			},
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
			durable:      map[string]bool{"source_history": true},
			required:     nil,
			constrain:    false,
			wantRetained: []string{"source_history"},
			wantProcText: "history procedure",
		},
		{
			name:         "constrained empty required set",
			durable:      map[string]bool{"source_history": true},
			required:     nil,
			constrain:    true,
			wantRetained: nil,
			wantOmitted:  "source_history",
			wantProcText: "bounded procedure",
		},
		{
			name:         "constrained nonempty required set",
			durable:      map[string]bool{"web_search": true, "fetch_url": true, "source_history": true},
			required:     map[string]bool{"web_search": true, "fetch_url": true},
			constrain:    true,
			wantRetained: []string{"fetch_url", "web_search"},
			wantOmitted:  "source_history",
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
			if f.previewCalls != 1 || f.fitCalls != 1 || len(f.procedureOffers) != 2 || !slices.Contains(f.procedureOffers[0], tc.wantOmitted) || slices.Contains(f.procedureOffers[1], tc.wantOmitted) {
				t.Fatalf("bounded projection: previewCalls=%d fitCalls=%d offers=%v", f.previewCalls, f.fitCalls, f.procedureOffers)
			}
			if slices.Contains(namesOf(turn.Req.Tools), tc.wantOmitted) || !slices.Contains(namesOf(turn.Req.Tools), "request_tools") || !tc.durable[tc.wantOmitted] {
				t.Fatalf("tools=%v durable=%v", namesOf(turn.Req.Tools), tc.durable)
			}
		})
	}
}

// The history of a request is fitted for the programs its turn admits, under
// the session they were resolved for.
func TestRequestHistoryIsFittedWithTheTurnsPrograms(t *testing.T) {
	f := newBudgetTestFixture(budgetTestCase{durable: map[string]bool{"source_history": true}, wantProcText: "history procedure"})
	programs := promptstest.DatabasePrograms(recordrelations.Reach{}, map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true}})
	var resolvedFor string
	f.loop.Tools.Deps.ProgramReach = func(ctx context.Context, _, _ string) *toolreach.ProgramTable {
		resolvedFor = sandbox.SessionIDFromContext(ctx)
		return programs
	}
	var fitted toolreach.Request
	f.loop.Model.Deps.FitRequest = func(ctx context.Context, _ *api.Session, _ []api.Message, req modelcall.CompletionRequest) (modelcall.CompletionRequest, error) {
		fitted = toolreach.FromContext(ctx)
		return req, nil
	}
	st := &promptLoopTurnState{}
	_, err := f.loop.Model.buildTurnRequest(t.Context(), f.sess, f.sess.ID, f.history, prompts.CoordinatorProfileID, 0, 20, false, st)
	testutil.FailErr(t, "buildTurnRequest", err)
	if got := fitted.RecordsDatabase(recordrelations.Messages); got == "" || resolvedFor != f.sess.ID {
		t.Fatalf("history fitted with records at %q, programs resolved for %q", got, resolvedFor)
	}
}

func TestBuildTurnRequestBoundedRefusalsLeaveNoSideEffects(t *testing.T) {
	tc := budgetTestCase{
		name:         "constrained empty required set",
		durable:      map[string]bool{"source_history": true},
		required:     nil,
		constrain:    true,
		wantOmitted:  "source_history",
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
		if f.previewCalls != 1 || f.anchorCalls != 1 || f.feedbackTakes != 0 || f.fitCalls != 0 {
			t.Fatalf("bounded-only refusal counts: preview=%d anchor=%d take=%d fit=%d, want 1/1/0/0", f.previewCalls, f.anchorCalls, f.feedbackTakes, f.fitCalls)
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
		if f.previewCalls != 1 || f.fitCalls != 1 || f.anchorCalls != 1 || f.feedbackTakes != 1 || !slices.Equal(f.order, []string{"evaluate", "take"}) {
			t.Fatalf("second fit refusal counts: preview=%d fit=%d anchor=%d take=%d order=%v", f.previewCalls, f.fitCalls, f.anchorCalls, f.feedbackTakes, f.order)
		}
		if failedState.reader.Fingerprint() != "" || failedState.output.policyCheck != nil || !tc.durable[tc.wantOmitted] {
			t.Fatalf("second fit refusal leaked state: reader=%q policyCheck=%v durable=%v", failedState.reader.Fingerprint(), failedState.output.policyCheck != nil, tc.durable)
		}
	})
}

type fixedBudgetStub struct {
	window   int
	output   int
	headroom int
}

func (b fixedBudgetStub) RequestBudget(_ context.Context, _ string, req modelcall.CompletionRequest) modelcall.RequestBudget {
	return modelcall.RequestBudget{
		Window:        b.window,
		Input:         modelcall.EstimateRequestInput(req),
		Output:        b.output,
		Headroom:      b.headroom,
		MinimumOutput: 128,
	}
}

type spyRequestPolicies struct {
	groupsCalls int
	noticeCalls int
}

func (s *spyRequestPolicies) PolicyMessageGroups([]api.Message) [][]api.Message {
	s.groupsCalls++
	return nil
}

func (s *spyRequestPolicies) PolicyContextNotice(context.Context, *api.Session) (api.Message, error) {
	s.noticeCalls++
	return api.Message{ID: "policy-notice", Role: api.MessageRoleSystem, Content: "deferred policy"}, nil
}

func newRealHistoryBudgetService(t *testing.T, window int) (*store.Repositories, *api.Session, *history.Service) {
	t.Helper()
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{ProviderID: "mock", Model: "mock"}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	sess.AgentType = prompts.CoordinatorProfileID
	sess.WorkspacePath = "/tmp/repo"
	sess.Posture = api.SessionPostureBuild
	cfg := compaction.DefaultCompactionConfig()
	cfg.ModelContextWindow = window
	svc := history.New(sessionStore.Sessions, sessionStore.Transcript, sessionStore.Compaction, nil, nil, nil, nil, func(context.Context, *api.Session) bool { return true })
	svc.Compactor = compaction.NewSimpleCompactor(cfg, nil)
	return sessionStore, sess, svc
}

func TestBuildTurnRequestRealHistoryChangedReserve(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	sessionStore, sess, historySvc := newRealHistoryBudgetService(t, 4096)

	userRow := api.Message{
		ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser,
		Content:      "inspect",
		ContentParts: []api.MessageContentPart{{Content: "inspect", Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser}},
	}
	testutil.FailErr(t, "append user", sessionStore.Transcript.AppendMessages(t.Context(), sess.ID, userRow))
	rows, err := sessionStore.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read rows", err)

	budgets := fixedBudgetStub{window: 4096, output: 2048, headroom: 256}
	standing := api.Message{ID: "standing", Role: api.MessageRoleSystem, Content: strings.Repeat("Standing context block. ", 400), ContextPinned: true}
	advisory := "Code: ADVISORY_RESERVE\n" + strings.Repeat("Advisory boundary detail. ", 60)

	var inbox []api.Message
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Policy:              registryTestPolicy{metas: []tools.ToolMeta{{Name: "command"}, {Name: "request_tools"}, {Name: "source_history", Deferred: true}}},
			LoadedTools:         func(string) map[string]bool { return map[string]bool{"source_history": true} },
			RequiredLoadedTools: func(string) map[string]bool { return nil },
			BuildMessages: func(_ context.Context, _ *api.Session, h []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return append([]api.Message{standing}, h...), nil
			},
		},
		Inbox: InboxDeps{
			TakePolicyFeedback: func(context.Context, string) ([]api.Message, error) {
				out := slices.Clone(inbox)
				inbox = nil
				return out, nil
			},
		},
		Closeout: CloseoutDeps{
			EvaluateContentAnchor: func(_ context.Context, _ *api.Session, _ string, _ oar.ContentObservation, _ string, _ map[string]any) (*guidance.Refusal, bool) {
				inbox = append(inbox, api.Message{ID: "adv-1", Role: api.MessageRoleSystem, Content: advisory})
				return nil, false
			},
		},
		Model: ModelDeps{
			PreviewFitRequest: func(ctx context.Context, s *api.Session, h []api.Message, req modelcall.CompletionRequest) error {
				return historySvc.PreviewFitRequest(ctx, s, h, req, budgets)
			},
			FitRequest: func(ctx context.Context, s *api.Session, h []api.Message, req modelcall.CompletionRequest) (modelcall.CompletionRequest, error) {
				if req.MaxTokens != 0 {
					t.Fatalf("final FitRequest received stale preflight MaxTokens=%d, want 0", req.MaxTokens)
				}
				return historySvc.FitRequest(ctx, s, h, req, budgets, nil)
			},
		},
	})

	st := &promptLoopTurnState{}
	turn, err := loop.Model.buildTurnRequest(t.Context(), sess, sess.ID, rows, prompts.CoordinatorProfileID, 0, 20, false, st)
	testutil.FailErr(t, "buildTurnRequest with real history + advisory", err)
	if countContent(turn.Req.Messages, advisory) != 1 || countContent(st.history, advisory) != 1 {
		t.Fatalf("advisory missing from fitted request/history")
	}
	if turn.Req.MaxTokens <= 0 || turn.Req.MaxTokens >= budgets.output {
		t.Fatalf("fitted MaxTokens = %d, want fresh reduced reserve in (0, %d)", turn.Req.MaxTokens, budgets.output)
	}
}

func TestBuildTurnRequestRealHistoryRejectedInputNoSideEffects(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	sessionStore, sess, historySvc := newRealHistoryBudgetService(t, 1400)

	var seed []api.Message
	for i := range 6 {
		seed = append(seed,
			api.Message{ID: "a-" + string(rune('0'+i)), Role: api.MessageRoleAssistant, Content: strings.Repeat("older assistant turn ", 35)},
			api.Message{ID: "u-" + string(rune('0'+i)), Role: api.MessageRoleUser, Content: strings.Repeat("older user turn ", 35)},
		)
	}
	seed = append(seed, api.Message{
		ID: "u-current", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser,
		Content:      "active request",
		ContentParts: []api.MessageContentPart{{Content: "active request", Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser}},
	})
	testutil.FailErr(t, "append transcript", sessionStore.Transcript.AppendMessages(t.Context(), sess.ID, seed...))
	rows, err := sessionStore.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read transcript", err)

	tightBudgets := fixedBudgetStub{window: 1400, output: 512, headroom: 128}
	policies := &spyRequestPolicies{}
	standing := api.Message{ID: "standing", Role: api.MessageRoleSystem, Content: strings.Repeat("Standing frame. ", 30), ContextPinned: true}

	anchorSentinel := errors.New("content anchor refused test input")
	anchorCalls := 0
	rejectContent := true
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Policy:              registryTestPolicy{metas: []tools.ToolMeta{{Name: "command"}, {Name: "request_tools"}, {Name: "source_history", Deferred: true}}},
			LoadedTools:         func(string) map[string]bool { return map[string]bool{"source_history": true} },
			RequiredLoadedTools: func(string) map[string]bool { return nil },
			BuildMessages: func(_ context.Context, _ *api.Session, h []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return append([]api.Message{standing}, h...), nil
			},
		},
		Closeout: CloseoutDeps{
			EvaluateContentAnchor: func(_ context.Context, _ *api.Session, _ string, _ oar.ContentObservation, _ string, _ map[string]any) (*guidance.Refusal, bool) {
				anchorCalls++
				if !rejectContent {
					return nil, false
				}
				return (&guidance.Refusal{Body: "rejected by content anchor"}).WithCause(anchorSentinel), true
			},
		},
		Model: ModelDeps{
			PreviewFitRequest: func(ctx context.Context, s *api.Session, h []api.Message, req modelcall.CompletionRequest) error {
				return historySvc.PreviewFitRequest(ctx, s, h, req, tightBudgets)
			},
			FitRequest: func(ctx context.Context, s *api.Session, h []api.Message, req modelcall.CompletionRequest) (modelcall.CompletionRequest, error) {
				return historySvc.FitRequest(ctx, s, h, req, tightBudgets, policies)
			},
		},
	})

	_, err = loop.Model.buildTurnRequest(t.Context(), sess, sess.ID, rows, prompts.CoordinatorProfileID, 0, 20, false, &promptLoopTurnState{})
	if !errors.Is(err, anchorSentinel) {
		t.Fatalf("buildTurnRequest err = %v, want sentinel %v", err, anchorSentinel)
	}
	if anchorCalls != 1 {
		t.Fatalf("content anchor calls = %d, want 1", anchorCalls)
	}
	if policies.groupsCalls != 0 || policies.noticeCalls != 0 {
		t.Fatalf("rejected input triggered policy side effects: groups=%d notice=%d", policies.groupsCalls, policies.noticeCalls)
	}
	generous := fixedBudgetStub{window: 65536, output: 2048, headroom: 256}
	fitted, err := historySvc.FitRequest(t.Context(), sess, rows, modelcall.CompletionRequest{
		Model:    sess.Model,
		Messages: append([]api.Message{standing}, rows...),
	}, generous, nil)
	testutil.FailErr(t, "subsequent FitRequest", err)
	if !reflect.DeepEqual(fitted.Debug.HistoryCut, modelcall.HistoryCutFacts{}) {
		t.Fatalf("premature HistoryCut leaked into subsequent request: %+v", fitted.Debug.HistoryCut)
	}
	if len(fitted.Messages) != len(rows)+1 {
		t.Fatalf("subsequent request lost canonical rows: got %d messages, want %d", len(fitted.Messages), len(rows)+1)
	}

	// Same-budget allowed control: when the content anchor allows the request, buildTurnRequest succeeds.
	rejectContent = false
	req, err := loop.Model.buildTurnRequest(t.Context(), sess, sess.ID, rows, prompts.CoordinatorProfileID, 0, 20, false, &promptLoopTurnState{})
	testutil.FailErr(t, "same-budget allowed control", err)
	if anchorCalls != 2 || len(req.Req.Messages) == 0 {
		t.Fatalf("allowed control anchorCalls=%d messages=%d, want 2 and non-empty", anchorCalls, len(req.Req.Messages))
	}
}
