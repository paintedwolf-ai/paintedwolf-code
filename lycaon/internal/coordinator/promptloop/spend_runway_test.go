package promptloop

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolpolicy/toolpolicytest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

type softStopSequenceLLM struct {
	completions  []*modelcall.Completion
	index        int
	requestTools [][]string
	requests     []modelcall.CompletionRequest
}

func (s *softStopSequenceLLM) Complete(ctx context.Context, _ modelcall.CompletionRequest) (*modelcall.Completion, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.index >= len(s.completions) {
		return nil, fmt.Errorf("unexpected model turn %d", s.index+1)
	}
	out := *s.completions[s.index]
	s.index++
	return &out, nil
}

func (s *softStopSequenceLLM) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	names := make([]string, 0, len(req.Tools))
	for _, meta := range req.Tools {
		names = append(names, meta.Name)
	}
	s.requestTools = append(s.requestTools, names)
	s.requests = append(s.requests, req)
	ch := make(chan modelcall.StreamChunk, 1)
	completion, err := s.Complete(ctx, req)
	if err != nil {
		close(ch)
		return ch, err
	}
	ch <- modelcall.StreamChunk{Content: completion.Content, ToolCalls: completion.ToolCalls, Done: true}
	close(ch)
	return ch, nil
}

type softStopToolPolicy struct{ toolpolicytest.NoProjectRules }

func (softStopToolPolicy) ListForPrompt(context.Context, *api.Session, string) []tools.ToolMeta {
	return []tools.ToolMeta{{Name: "read"}, {Name: "task"}}
}

func (softStopToolPolicy) EvaluateInvoke(context.Context, *api.Session, string, map[string]any) error {
	return nil
}

func TestMaybeSpendRunwayNudge(t *testing.T) {
	var calls int
	var gotCeiling float64
	loop := NewPromptLoop(PromptLoopDeps{
		Nudges: NudgesDeps{
			SpendRunwayNudge: func(_ context.Context, _ *api.Session, _ prompts.Reader, ceilingUSD float64) HostNudge {
				calls++
				gotCeiling = ceilingUSD
				return HostNudge{Content: "spend runway heads-up"}
			},
		},
		Projection: ProjectionDeps{
			AppendMessages: func(_ context.Context, _ string, _ ...api.Message) error {
				return nil
			},
		},
	})
	sess := &api.Session{ID: "s1"}
	st := &promptLoopTurnState{}
	history := []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "hi"}}

	got, err := loop.Nudges.maybeSpendRunwayNudge(context.Background(), sess, "s1", history, SpendRunway{Low: true, CeilingUSD: 5}, st)
	testutil.FailErr(t, "turnNudges{loop}.maybeSpendRunwayNudge failed", err)
	if calls != 1 || gotCeiling != 5 {
		t.Fatalf("calls=%d ceiling=%v", calls, gotCeiling)
	}
	if len(got) != 2 {
		t.Fatalf("history len = %d want 2", len(got))
	}

	got2, err := loop.Nudges.maybeSpendRunwayNudge(context.Background(), sess, "s1", got, SpendRunway{Low: false, CeilingUSD: 5}, st)
	testutil.FailErr(t, "turnNudges{loop}.maybeSpendRunwayNudge failed", err)
	if calls != 1 {
		t.Fatalf("Low=false called nudge: %d", calls)
	}
	if len(got2) != 2 {
		t.Fatalf("history grew when Low=false")
	}
}

func TestApplySpendCeilingGrantsOneCoordinatorWindDown(t *testing.T) {
	ceilingErr := errors.New("ceiling reached")
	loop := NewPromptLoop(PromptLoopDeps{
		Nudges: NudgesDeps{
			SpendSoftStopNudge: func(context.Context, *api.Session, prompts.Reader) HostNudge {
				return HostNudge{Content: "bounded landing"}
			},
			CheckSpendCeiling: func(context.Context, string, *api.Session) (SpendCeilingCheck, error) {
				return SpendCeilingCheck{SoftStop: true}, ceilingErr
			},
			IsSpendCeiling: func(err error) bool { return errors.Is(err, ceilingErr) },
		},
	})
	st := &promptLoopTurnState{turnStreamState: turnStreamState{lastAssistantID: "a1"}}
	decision, err := loop.Nudges.applySpendCeiling(
		context.Background(), &api.Session{ID: "s1"}, "s1", "implement", "prompt", 10,
		PromptRunInput{}, st,
	)
	if err != nil {
		t.Fatalf("applySpendCeiling: %v", err)
	}
	if decision.WindDown.Content != "bounded landing" || !st.spendSoftStopGranted {
		t.Fatalf("decision=%+v state=%+v", decision, st)
	}
}

// The wind-down round withholds every tool that starts or resumes a worker
// and keeps the change tools.
func TestSoftStopDropsWorkerDelegation(t *testing.T) {
	calls := []api.ToolCall{{Name: "task", ID: "t1"}, {Name: "instruct_worker", ID: "i1"}, {Name: "answer_decision", ID: "a1"}, {Name: "promote_overlay", ID: "p1"}}
	got := filterSpendSoftStopToolCalls(calls)
	if len(got) != 1 || got[0].Name != "promote_overlay" {
		t.Fatalf("filtered calls = %+v", got)
	}
	metas := filterSpendSoftStopToolMetas([]tools.ToolMeta{{Name: "task"}, {Name: "instruct_worker"}, {Name: "answer_decision"}, {Name: "read"}}, make(modelcall.ToolSelection))
	if len(metas) != 1 || metas[0].Name != "read" {
		t.Fatalf("filtered metadata = %+v", metas)
	}
}

func TestPromptLoopSoftStopAllowsOneToolRoundThenClosesOut(t *testing.T) {
	for _, tc := range []struct {
		name, guidance string
		wantCalls      int
	}{
		{"with guidance", "Use one bounded wind-down round.", 3},
		{"missing guidance", "", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ceilingErr := errors.New("ceiling reached")
			client := &softStopSequenceLLM{completions: []*modelcall.Completion{
				{ToolCalls: []api.ToolCall{{Name: "read", ID: "before", Args: map[string]any{"path": "a"}}}},
				{ToolCalls: []api.ToolCall{{Name: "read", ID: "landing", Args: map[string]any{"path": "b"}}}},
				{Content: "Landed with the best usable result."},
			}}
			if tc.guidance == "" {
				client.completions = append(client.completions[:1], client.completions[2])
			}
			messages := storetest.New(t, testdbseed.DefaultProjectID, "project")
			deps := StoreDeps(messages)
			deps.Model.LLM = client
			deps.Context.Policy = softStopToolPolicy{}
			deps.Context.Tools = toolstest.NewRegistry()
			var checks int
			deps.Nudges.CheckSpendCeiling = func(context.Context, string, *api.Session) (SpendCeilingCheck, error) {
				checks++
				if checks == 1 {
					return SpendCeilingCheck{}, nil
				}
				return SpendCeilingCheck{SoftStop: true}, ceilingErr
			}
			deps.Nudges.IsSpendCeiling = func(err error) bool { return errors.Is(err, ceilingErr) }
			deps.Nudges.SpendSoftStopNudge = func(context.Context, *api.Session, prompts.Reader) HostNudge {
				return HostNudge{Content: tc.guidance}
			}
			deps.Closeout.TurnCloseoutNudge = func(context.Context, *api.Session, prompts.Reader, TurnCloseoutCause) HostNudge {
				return HostNudge{Content: "Give the final prose closeout."}
			}
			var admitted int
			deps.Projection.AdmitModelResponse = func(_ context.Context, _ string, attemptID string) error {
				if attemptID != "attempt" {
					t.Fatalf("admitted attempt = %q", attemptID)
				}
				admitted++
				return nil
			}
			loop := NewPromptLoopForTest(deps)
			sess, err := messages.Sessions.Create(
				context.Background(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, "project",
			)
			testutil.FailErr(t, "create session", err)
			result, err := loop.Run(context.Background(), PromptRunInput{
				TurnID: "turn", AttemptID: "attempt",
				SessionID: sess.ID,
				Session:   sess,
				History:   []api.Message{{Role: api.MessageRoleUser, Content: "finish it"}},
				ProfileID: "implement",
				ToolCtx: tools.ToolContext{
					Identity: tools.InvocationIdentity{SessionID: sess.ID},
				},
			})
			testutil.FailErr(t, "run prompt loop", err)
			if admitted != tc.wantCalls || result.Closeout == nil || result.Closeout.ID != result.LastAssistantID || result.Closeout.Content != result.LastAssistantContent {
				t.Fatalf("execution admission=%d sealed=%+v result=%+v", admitted, result.Closeout, result)
			}
			if checks != tc.wantCalls || client.index != tc.wantCalls {
				t.Fatalf("checks=%d model turns=%d want %d each", checks, client.index, tc.wantCalls)
			}
			if client.requests[tc.wantCalls-1].ToolUse != modelcall.ToolUseForbidden {
				t.Fatal("final closeout permitted tool calls")
			}
			if tc.guidance != "" && !slices.ContainsFunc(client.requests[1].Messages, func(msg api.Message) bool { return strings.Contains(msg.Content, tc.guidance) }) {
				t.Fatal("wind-down request missing spend guidance")
			}
			if tc.guidance != "" && (client.requests[1].ToolUse != modelcall.ToolUseAllowed || slices.Contains(client.requestTools[1], "task")) {
				t.Fatalf("wind-down advertised tools = %v", client.requestTools)
			}
			if result.LastAssistantContent != "Landed with the best usable result." {
				t.Fatalf("content = %q", result.LastAssistantContent)
			}
		})
	}
}

func TestPromptLoopSoftStopMissingCopyEntersSafeProseCloseout(t *testing.T) {
	ceilingErr := errors.New("ceiling reached")
	client := &softStopSequenceLLM{completions: []*modelcall.Completion{
		{ToolCalls: []api.ToolCall{{Name: "read", ID: "before", Args: map[string]any{"path": "a"}}}},
		{Content: "Safe prose closeout without wind-down tool round."},
	}}
	messages := storetest.New(t, testdbseed.DefaultProjectID, "project")
	deps := StoreDeps(messages)
	deps.Model.LLM = client
	deps.Context.Policy = softStopToolPolicy{}
	deps.Context.Tools = toolstest.NewRegistry()
	var checks int
	deps.Nudges.CheckSpendCeiling = func(context.Context, string, *api.Session) (SpendCeilingCheck, error) {
		checks++
		if checks == 1 {
			return SpendCeilingCheck{}, nil
		}
		return SpendCeilingCheck{SoftStop: true}, ceilingErr
	}
	deps.Nudges.IsSpendCeiling = func(err error) bool { return errors.Is(err, ceilingErr) }
	// Empty nudge signals unavailable required wind-down copy (e.g. unregistered hint code).
	deps.Nudges.SpendSoftStopNudge = func(context.Context, *api.Session, prompts.Reader) HostNudge {
		return HostNudge{}
	}
	var closeoutCause TurnCloseoutCause
	deps.Closeout.TurnCloseoutNudge = func(_ context.Context, _ *api.Session, _ prompts.Reader, cause TurnCloseoutCause) HostNudge {
		closeoutCause = cause
		return HostNudge{Content: "Give the final prose closeout."}
	}
	loop := NewPromptLoopForTest(deps)
	sess, err := messages.Sessions.Create(
		context.Background(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, "project",
	)
	testutil.FailErr(t, "create session", err)
	result, err := loop.Run(context.Background(), PromptRunInput{
		TurnID: "turn", AttemptID: "attempt",
		SessionID: sess.ID,
		Session:   sess,
		History:   []api.Message{{Role: api.MessageRoleUser, Content: "finish it"}},
		ProfileID: "implement",
		ToolCtx: tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: sess.ID},
		},
	})
	testutil.FailErr(t, "run prompt loop", err)
	if checks != 2 || client.index != 2 {
		t.Fatalf("checks=%d model turns=%d want 2/2 (no tool wind-down round)", checks, client.index)
	}
	if closeoutCause.Reason != TurnCloseoutSpendCeiling {
		t.Fatalf("closeout cause = %+v, want %q", closeoutCause, TurnCloseoutSpendCeiling)
	}
	if result.LastAssistantContent != "Safe prose closeout without wind-down tool round." {
		t.Fatalf("content = %q", result.LastAssistantContent)
	}
}

func TestContextOverflow400TriggersCompactionAndOneRetry(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/chat/completions":
			call := attempts.Add(1)
			if call == 1 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"code":400,"message":"request (33442 tokens) exceeds the available context size (32768 tokens), try increasing it","type":"exceed_context_size_error","n_prompt_tokens":33442,"n_ctx":32768}}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"chatcmpl-1","choices":[{"index":0,"message":{"role":"assistant","content":"recovered after compaction"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4096,"completion_tokens":12,"total_tokens":4108}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	provider := openaicompat.New("openai-compatible", srv.URL+"/v1", "", []modelinfo.Entry{{ID: "qwen2.5-coder"}}).
		WithProfile(providerprofile.LocalInference(providerprofile.OpenAI()))

	var compactCalled int
	var observedWindow int
	var observedPrompts []int
	loop := NewPromptLoop(PromptLoopDeps{
		Model: ModelDeps{
			LLM:              provider,
			CompactionConfig: staticCompactionConfig,
			CompactAfterContextOverflow: func(_ context.Context, _ *api.Session, history []api.Message, reportedWindow int) ([]api.Message, error) {
				compactCalled++
				observedWindow = reportedWindow
				if len(history) > 2 {
					return history[len(history)-2:], nil
				}
				return history, nil
			},
			RecordCompactionTokenObservation: func(_, _, _ string, reportedPromptTokens, _ int) {
				observedPrompts = append(observedPrompts, reportedPromptTokens)
			},
		},
		Projection: ProjectionDeps{
			AppendMessages: func(_ context.Context, _ string, _ ...api.Message) error {
				return nil
			},
		},
		Context: ContextDeps{
			Policy: &recordingToolPolicy{},
			BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return history, nil
			},
		},
	})

	sess := &api.Session{
		ID:            "s-overflow",
		ProviderID:    "openai-compatible",
		Model:         "qwen2.5-coder",
		WorkspacePath: t.TempDir(),
	}
	initialHistory := []api.Message{
		{ID: "m1", Role: api.MessageRoleUser, Content: strings.Repeat("earlier context ", 500)},
		{ID: "m2", Role: api.MessageRoleAssistant, Content: strings.Repeat("earlier reply ", 500)},
		{ID: "m3", Role: api.MessageRoleUser, Content: "please summarize"},
	}
	st := &promptLoopTurnState{history: append([]api.Message(nil), initialHistory...)}

	completion, _, err := loop.Model.completeStream(
		context.Background(),
		sess,
		sess.ID,
		initialHistory,
		"coordinator",

		0,
		4,
		false,
		st,
		nil,
	)
	if err != nil {
		t.Fatalf("completeStream failed after overflow recovery: %v", err)
	}
	if completion == nil || completion.Content != "recovered after compaction" {
		t.Fatalf("completion = %+v; want 'recovered after compaction'", completion)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("chat completion attempts = %d want 2 (initial + 1 retry)", got)
	}
	if compactCalled != 1 {
		t.Fatalf("CompactAfterContextOverflow calls = %d want 1", compactCalled)
	}
	if observedWindow != 32768 {
		t.Fatalf("observedWindow=%d; want 32768", observedWindow)
	}
	if cfg, ok := loop.Model.effectiveCompactionConfig(t.Context(), sess); !ok || cfg.ModelContextWindow != staticCompactionConfig(t.Context(), sess).ModelContextWindow {
		t.Fatal("one response changed the session's configured compaction window")
	}
	if len(observedPrompts) != 2 || observedPrompts[0] != 33442 || observedPrompts[1] != 4096 {
		t.Fatalf("observedPrompts = %v want [33442 4096]", observedPrompts)
	}
	entry, ok := provider.ModelEntry("qwen2.5-coder")
	if !ok || entry.ContextLength != 32768 {
		t.Fatalf("provider ModelEntry = %+v, ok=%v; want ContextLength=32768", entry, ok)
	}
}

func TestContextOverflow400RetryFailsTurnAfterSingleRetry(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" {
			attempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"This model's maximum context length is 16384 tokens. However, your messages resulted in 20000 tokens.","type":"invalid_request_error","code":"context_length_exceeded"}}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	provider := openaicompat.New("openai-compatible", srv.URL+"/v1", "", []modelinfo.Entry{{ID: "qwen2.5-coder"}}).
		WithProfile(providerprofile.LocalInference(providerprofile.OpenAI()))

	loop := NewPromptLoop(PromptLoopDeps{
		Model: ModelDeps{
			LLM: provider,
		},
		Tools: ToolsDeps{
			PolicyCode:                  stockPolicyCode,
			CompactOversizedToolResults: func(context.Context, string, *api.Session) error { return nil },
			ReloadHistory: func(context.Context, string, *api.Session, string) ([]api.Message, error) {
				return []api.Message{
					{ID: "m1", Role: api.MessageRoleUser, Content: "first"},
					{ID: "m2", Role: api.MessageRoleAssistant, Content: "second"},
					{ID: "m3", Role: api.MessageRoleUser, Content: "third"},
				}, nil
			},
		},
		Context: ContextDeps{
			Policy: &recordingToolPolicy{},
			BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return history, nil
			},
		},
	})
	sess := &api.Session{ID: "s-overflow-fail", ProviderID: "openai-compatible", Model: "qwen2.5-coder", WorkspacePath: t.TempDir()}
	st := &promptLoopTurnState{}
	_, _, err := loop.Model.completeStream(
		context.Background(),
		sess,
		sess.ID,
		[]api.Message{
			{ID: "m1", Role: api.MessageRoleUser, Content: "first"},
			{ID: "m2", Role: api.MessageRoleAssistant, Content: "second"},
			{ID: "m3", Role: api.MessageRoleUser, Content: "third"},
		},
		"coordinator",

		0,
		4,
		false,
		st,
		nil,
	)
	if err == nil {
		t.Fatal("expected error when retry also overflows")
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d want 2 (1 initial + 1 retry)", got)
	}
	tooSmall, ok := failure.AsProviderContextTooSmall(err)
	if !ok || tooSmall.MaxContext != 0 {
		t.Fatalf("expected typed overflow without a structured capacity, got %T: %v", err, err)
	}
}
