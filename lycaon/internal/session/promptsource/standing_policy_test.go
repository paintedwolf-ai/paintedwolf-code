package promptsource

import (
	"context"
	"slices"
	"sort"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/sandbox"
	sessionlimits "github.com/lycaon/lycaon/internal/session/limits"
	"github.com/lycaon/lycaon/internal/session/loading"
	"github.com/lycaon/lycaon/internal/session/policyfacts"
	"github.com/lycaon/lycaon/internal/session/policyfeedback"
	"github.com/lycaon/lycaon/internal/session/policyindex"
	"github.com/lycaon/lycaon/internal/session/profiles"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnguards"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type prodTestRegistry struct {
	mu      sync.RWMutex
	base    tools.ToolRegistry
	removed map[string]bool
}

func newProdTestRegistry() *prodTestRegistry {
	return &prodTestRegistry{base: tools.NewDefaultRegistry(), removed: map[string]bool{}}
}

func (r *prodTestRegistry) remove(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.removed[name] = true
}

func (r *prodTestRegistry) Register(name string, handler tools.ToolHandler) error {
	return r.base.Register(name, handler)
}

func (r *prodTestRegistry) RegisterDefinition(def tools.Definition) error {
	return r.base.RegisterDefinition(def)
}

func (r *prodTestRegistry) Definition(name string) (tools.Definition, bool) {
	r.mu.RLock()
	if r.removed[name] {
		r.mu.RUnlock()
		return tools.Definition{}, false
	}
	r.mu.RUnlock()
	return r.base.Definition(name)
}

func (r *prodTestRegistry) Run(ctx context.Context, name string, args map[string]any, tctx tools.ToolContext) (string, error) {
	r.mu.RLock()
	if r.removed[name] {
		r.mu.RUnlock()
		return "", context.Canceled
	}
	r.mu.RUnlock()
	return r.base.Run(ctx, name, args, tctx)
}

func (r *prodTestRegistry) List() []tools.ToolMeta {
	r.mu.RLock()
	defer r.mu.RUnlock()
	all := r.base.List()
	out := make([]tools.ToolMeta, 0, len(all))
	for _, meta := range all {
		if !r.removed[meta.Name] {
			out = append(out, meta)
		}
	}
	return out
}

type prodPolicyLister struct {
	mu      sync.RWMutex
	reg     tools.ToolRegistry
	revoked map[string]bool
}

func (l *prodPolicyLister) revoke(names ...string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, n := range names {
		l.revoked[n] = true
	}
}

func (l *prodPolicyLister) List(_ context.Context, _ platform.ToolFilter) ([]tools.ToolMeta, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	all := l.reg.List()
	out := make([]tools.ToolMeta, 0, len(all))
	for _, meta := range all {
		if l.revoked[meta.Name] {
			continue
		}
		out = append(out, meta)
	}
	return out, nil
}

func (l *prodPolicyLister) Evaluate(_ context.Context, eval rules.EvalContext) (*rules.RuleOutcome, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if l.revoked[eval.ToolName] {
		return &rules.RuleOutcome{Allowed: false, Code: "POLICY_REVOKED"}, nil
	}
	return &rules.RuleOutcome{Allowed: true}, nil
}

type scriptedStandingClient struct {
	mu      sync.Mutex
	round   int
	offered [][]string
	onRound func(round int, req modelcall.CompletionRequest) (modelcall.Completion, error)
}

func (c *scriptedStandingClient) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	comp, err := c.next(req)
	return &comp, err
}

func (c *scriptedStandingClient) Stream(_ context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	comp, err := c.next(req)
	if err != nil {
		return nil, err
	}
	ch := make(chan modelcall.StreamChunk, 2)
	ch <- modelcall.StreamChunk{
		Content:    comp.Content,
		ToolCalls:  comp.ToolCalls,
		ProviderID: comp.ProviderID,
		Model:      comp.Model,
	}
	ch <- modelcall.StreamChunk{
		Done:         true,
		FinishReason: "stop",
		ProviderID:   comp.ProviderID,
		Model:        comp.Model,
	}
	close(ch)
	return ch, nil
}

func (c *scriptedStandingClient) next(req modelcall.CompletionRequest) (modelcall.Completion, error) {
	c.mu.Lock()
	r := c.round
	c.round++
	names := make([]string, len(req.Tools))
	for i, meta := range req.Tools {
		names[i] = meta.Name
	}
	sort.Strings(names)
	c.offered = append(c.offered, names)
	cb := c.onRound
	c.mu.Unlock()
	return cb(r, req)
}

func contractForProdTest(name string) toolcontract.Contract {
	if c, ok := toolcontract.Lookup(name); ok {
		return c
	}
	return toolcontract.External("mcp:" + name)
}

type prodStandingHarness struct {
	ledger       *turnload.Ledger
	loadingSvc   *loading.Service
	reg          *prodTestRegistry
	lister       *prodPolicyLister
	policyEngine toolpolicy.Engine
	sess         *api.Session
	client       *scriptedStandingClient
	loop         *promptloop.PromptLoop
	invoked      map[string]int
}

func newProdStandingHarness(t *testing.T) *prodStandingHarness {
	t.Helper()
	ledger := turnload.NewLedger()
	loadingSvc := &loading.Service{Ledger: ledger}
	reg := newProdTestRegistry()
	invoked := map[string]int{}
	for _, meta := range []tools.ToolMeta{
		{Name: "command", Description: "Run command"},
		{Name: "request_tools", Description: "Request tools"},
		{Name: "survey_repo", Deferred: true, Description: "Survey repo"},
		{Name: "verify", Deferred: true, Description: "Verify"},
		{Name: "web_search", Deferred: true, Description: "Web search"},
		{Name: "mcp_alpha", Deferred: true, Source: tools.ToolSourceMCP, SourceID: "alpha", Description: "MCP alpha"},
		{Name: "mcp_beta", Deferred: true, Source: tools.ToolSourceMCP, SourceID: "beta", Description: "MCP beta"},
	} {
		meta.ArgsSchema = map[string]any{"type": "object"}
		name := meta.Name
		testutil.FailErr(t, "register "+name, reg.RegisterDefinition(tools.Definition{
			Meta:     meta,
			Contract: contractForProdTest(name),
			Handler: func(_ context.Context, _ map[string]any, out tools.ToolContext) (string, error) {
				invoked[name]++
				if out.Effects.Out != nil {
					out.Effects.Out.OwnerInvoked = true
				}
				return "ran:" + name, nil
			},
		}))
	}

	lister := &prodPolicyLister{reg: reg, revoked: map[string]bool{}}
	policyEngine := toolpolicy.NewEngine(toolpolicy.EngineDeps{ToolLister: lister, Rules: lister})
	sess := &api.Session{
		ID:            "sess-prod-standing",
		WorkspacePath: t.TempDir(),
		Mode:          api.SessionModeAgent,
		ProviderID:    "anthropic-primary",
		Model:         "claude-sonnet-4-6",
	}
	loadable := []string{"survey_repo", "verify", "web_search", "mcp_alpha", "mcp_beta"}
	ledger.BeginTurn(sess.ID, turnload.TurnOpening{
		OpeningMessageID: "u1",
		Loadable:         loadable,
		Boundary:         turnload.Boundary{Cache: turnload.CacheCold, Reason: turnload.ColdFirstTurn},
	}, turnload.Decision{Tools: map[string]float64{"survey_repo": 0.9, "verify": 0.9, "mcp_alpha": 0.8, "mcp_beta": 0.8}})
	ledger.BeginTurn(sess.ID, turnload.TurnOpening{
		OpeningMessageID: "u2",
		Loadable:         loadable,
		Boundary:         turnload.Boundary{Cache: turnload.CacheWarm},
	}, turnload.Decision{})

	client := &scriptedStandingClient{}
	var transcript []api.Message
	loop := promptloop.NewPromptLoop(promptloop.PromptLoopDeps{
		Context: promptloop.ContextDeps{
			Limits: func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
			Tools:  reg,
			Policy: policyEngine,
			ResolveEffectiveMode: func(context.Context, string) (store.RootAuthority, error) {
				return store.RootAuthority{RootSessionID: sess.ID, Mode: api.SessionModeAgent, Started: true}, nil
			},
			HostFacts: func(_ context.Context, _ *api.Session) (prompts.HostFacts, error) {
				profiles, err := sandbox.LoadToolProfiles()
				if err != nil {
					return prompts.HostFacts{}, err
				}
				return prompts.HostFacts{SessionMode: string(api.SessionModeAgent), Profiles: profiles, RootCount: 1, WebSearch: true}, nil
			},
			BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return history, nil
			},
			ProjectRootCount: func(context.Context, *api.Session) int { return 1 },
			LoadedTools:      loadingSvc.LoadedTools,
			ContextSurfaceDeps: promptloop.ContextSurfaceDeps{
				WebSearchEnabled: func() bool { return true },
				ReconcileStandingTools: func(ctx context.Context, s *api.Session, permitted []tools.ToolMeta) []string {
					return loadingSvc.ReconcileStandingTools(ctx, s, permitted, reg)
				},
				ProposeSpeculativeTools: loadingSvc.ProposeSpeculativeTools,
				OnModelFailover:         loadingSvc.RecordModelFailover,
			},
		},
		Model: promptloop.ModelDeps{LLM: client},
		Closeout: promptloop.CloseoutDeps{
			EvaluateCloseoutBlock: func(context.Context, *api.Session, *oar.GuardContext) (*oar.Decision, error) {
				return nil, nil
			},
		},
		Projection: promptloop.ProjectionDeps{
			AppendMessages: func(_ context.Context, _ string, msgs ...api.Message) error {
				transcript = append(transcript, msgs...)
				return nil
			},
			UpdateMessage: func(context.Context, string, string, api.Message) error { return nil },
		},
	})
	return &prodStandingHarness{
		ledger:       ledger,
		loadingSvc:   loadingSvc,
		reg:          reg,
		lister:       lister,
		policyEngine: policyEngine,
		sess:         sess,
		client:       client,
		loop:         loop,
		invoked:      invoked,
	}
}

// TestProductionPromptLoopStandingPolicyReconciliationAndDenials runs a real
// PromptLoop.Run wired through production loading.Service.ReconcileStandingTools,
// loading.Service.ProposeSpeculativeTools, loading.Service.RecordModelFailover,
// and production toolpolicy.NewEngine to prove warm deferral, immediate withdrawal
// on unavailability and policy revocation, denied execution, and failover promotion.
func TestProductionPromptLoopStandingPolicyReconciliationAndDenials(t *testing.T) {
	ctx := context.Background()
	h := newProdStandingHarness(t)

	h.client.onRound = func(round int, _ modelcall.CompletionRequest) (modelcall.Completion, error) {
		switch round {
		case 0:
			// Round 1: propose speculative web_search (must defer), unregister mcp_alpha
			// (unavailable), and revoke still-registered verify + mcp_beta via policy.
			applied, deferred := h.loop.ProposeSpeculativeTools(ctx, h.sess, map[string]float64{"web_search": 0.95})
			if len(applied) != 0 || !slices.Equal(deferred, []string{"web_search"}) {
				t.Errorf("round 0: expected web_search deferred, got applied=%v deferred=%v", applied, deferred)
			}
			h.reg.remove("mcp_alpha")
			h.lister.revoke("verify", "mcp_beta")
			return modelcall.Completion{
				ProviderID: "anthropic-primary",
				Model:      "claude-sonnet-4-6",
				ToolCalls:  []api.ToolCall{{ID: "c1", Name: "survey_repo", Args: map[string]any{}}},
			}, nil
		case 1:
			// Round 2: attempt to invoke revoked verify and mcp_beta while provider fails over.
			return modelcall.Completion{
				ProviderID: "openai-backup",
				Model:      "gpt-5",
				ToolCalls: []api.ToolCall{
					{ID: "c2", Name: "verify", Args: map[string]any{}},
					{ID: "c3", Name: "mcp_beta", Args: map[string]any{}},
				},
			}, nil
		default:
			// Round 3: settle with prose after failover promoted web_search.
			return modelcall.Completion{
				ProviderID: "openai-backup",
				Model:      "gpt-5",
				Content:    "Completed after failover.",
			}, nil
		}
	}

	_, err := h.loop.Run(ctx, promptloop.PromptRunInput{
		SessionID:  h.sess.ID,
		Session:    h.sess,
		ProfileID:  prompts.CoordinatorProfileID,
		UserPrompt: "Inspect and verify",
		History:    []api.Message{{ID: "u2", Role: api.MessageRoleUser, Content: "Inspect and verify"}},
		ToolCtx: tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: h.sess.ID, Agent: prompts.CoordinatorProfileID},
		},
	})
	testutil.FailErr(t, "PromptLoop.Run", err)

	if len(h.client.offered) != 3 {
		t.Fatalf("expected 3 model rounds, got %d: %v", len(h.client.offered), h.client.offered)
	}
	for _, want := range []string{"survey_repo", "verify", "mcp_alpha", "mcp_beta"} {
		if !slices.Contains(h.client.offered[0], want) {
			t.Fatalf("round 0 missing %q: %v", want, h.client.offered[0])
		}
	}
	if slices.Contains(h.client.offered[0], "web_search") {
		t.Fatalf("round 0 should not offer web_search: %v", h.client.offered[0])
	}
	for _, absent := range []string{"mcp_alpha", "mcp_beta", "verify", "web_search"} {
		if slices.Contains(h.client.offered[1], absent) {
			t.Fatalf("round 1 leaked %q into req.Tools: %v", absent, h.client.offered[1])
		}
	}
	if !slices.Contains(h.client.offered[2], "web_search") {
		t.Fatalf("round 2 after failover missing promoted web_search: %v", h.client.offered[2])
	}
	for _, absent := range []string{"mcp_alpha", "mcp_beta", "verify"} {
		if slices.Contains(h.client.offered[2], absent) {
			t.Fatalf("round 2 after failover leaked revoked %q: %v", absent, h.client.offered[2])
		}
	}
	if h.invoked["survey_repo"] != 1 {
		t.Fatalf("expected survey_repo invoked once, got %d", h.invoked["survey_repo"])
	}
	if h.invoked["verify"] != 0 || h.invoked["mcp_beta"] != 0 || h.invoked["mcp_alpha"] != 0 {
		t.Fatalf("revoked/unavailable tools must never execute: %v", h.invoked)
	}
	if err := h.policyEngine.EvaluateInvoke(ctx, h.sess, "verify", nil); err == nil {
		t.Fatal("production toolpolicy.Engine.EvaluateInvoke must deny revoked verify")
	}
	if err := h.policyEngine.EvaluateInvoke(ctx, h.sess, "mcp_beta", nil); err == nil {
		t.Fatal("production toolpolicy.Engine.EvaluateInvoke must deny revoked mcp_beta")
	}
	if c := h.ledger.TurnCounters(h.sess.ID); c.MandatoryWithdrawals < 2 {
		t.Fatalf("expected >=2 mandatory withdrawals (unavailability + policy revocation), got %+v", c)
	}
	sawFailover := false
	for _, ev := range h.ledger.ChangeEvents(h.sess.ID) {
		if ev.Kind == turnload.StandingChangeFailover && ev.Reason == string(turnload.ColdModelChanged) {
			sawFailover = true
		}
	}
	if !sawFailover {
		t.Fatalf("expected typed StandingChangeFailover event, got %+v", h.ledger.ChangeEvents(h.sess.ID))
	}
}

func TestContextBuildWiresStandingToolCallbacks(t *testing.T) {
	ctx := t.Context()
	ledger := turnload.NewLedger()
	reg := newProdTestRegistry()
	for _, meta := range []tools.ToolMeta{
		{Name: "survey_repo", Deferred: true, Description: "Survey repo"},
		{Name: "verify", Deferred: true, Description: "Verify"},
		{Name: "web_search", Deferred: true, Description: "Web search"},
		{Name: "mcp_alpha", Deferred: true, Source: tools.ToolSourceMCP, SourceID: "alpha", Description: "MCP alpha"},
	} {
		meta.ArgsSchema = map[string]any{"type": "object"}
		testutil.FailErr(t, "register "+meta.Name, reg.RegisterDefinition(tools.Definition{
			Meta:     meta,
			Contract: contractForProdTest(meta.Name),
			Handler: func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
				return "ok", nil
			},
		}))
	}

	sess := &api.Session{
		ID:            "sess-ctx-build-standing",
		WorkspacePath: t.TempDir(),
		Mode:          api.SessionModeAgent,
		ProviderID:    "anthropic-primary",
		Model:         "claude-sonnet-4-6",
	}
	loadable := []string{"survey_repo", "verify", "web_search", "mcp_alpha"}
	ledger.BeginTurn(sess.ID, turnload.TurnOpening{
		OpeningMessageID: "u1",
		Loadable:         loadable,
		Boundary:         turnload.Boundary{Cache: turnload.CacheCold, Reason: turnload.ColdFirstTurn},
	}, turnload.Decision{Tools: map[string]float64{"survey_repo": 0.9, "verify": 0.9}})
	ledger.BeginTurn(sess.ID, turnload.TurnOpening{
		OpeningMessageID: "u2",
		Loadable:         loadable,
		Boundary:         turnload.Boundary{Cache: turnload.CacheWarm},
	}, turnload.Decision{})

	newContext := func(loadingSvc *loading.Service) *Context {
		prof := &profiles.Service{}
		scope := &sessionscope.Service{}
		return &Context{
			Guards: &turnguards.Service{
				Feedback:   &policyfeedback.Service{},
				Profiles:   prof,
				ToolPolicy: &policyfacts.Service{},
				Workspace:  scope,
			},
			Limits:      &sessionlimits.Service{},
			Loading:     loadingSvc,
			PolicyIndex: &policyindex.Service{},
			Profiles:    prof,
			Runtime:     coordinator.NewRuntime(coordinator.RuntimeDeps{}),
			Tools:       reg,
			WorkerState: &workeroutcomes.State{},
			Workspace:   scope,
		}
	}

	deps := newContext(&loading.Service{Ledger: ledger}).Build()

	// 1. Proposing speculative tools during a warm turn defers them.
	applied, deferred := deps.ProposeSpeculativeTools(ctx, sess, map[string]float64{
		"web_search": 0.95,
		"mcp_alpha":  0.85,
	})
	if len(applied) != 0 || !slices.Equal(deferred, []string{"mcp_alpha", "web_search"}) {
		t.Fatalf("ProposeSpeculativeTools = (applied=%v, deferred=%v), want ([], [mcp_alpha web_search])", applied, deferred)
	}
	loaded := deps.LoadedTools(sess.ID)
	if loaded["web_search"] || loaded["mcp_alpha"] {
		t.Fatalf("warm speculative tools must stay deferred, loaded=%v", loaded)
	}

	// 2. Reconcile after revoking active verify and deferred mcp_alpha.
	permitted := []tools.ToolMeta{
		{Name: "survey_repo"},
		{Name: "web_search"},
	}
	withdrawn := deps.ReconcileStandingTools(ctx, sess, permitted)
	if !slices.Equal(withdrawn, []string{"verify"}) {
		t.Fatalf("ReconcileStandingTools = %v, want [verify]", withdrawn)
	}
	if deferredAfter := ledger.DeferredSpeculative(sess.ID); !slices.Equal(deferredAfter, []string{"web_search"}) {
		t.Fatalf("deferred after revocation = %v, want [web_search]", deferredAfter)
	}
	loaded = deps.LoadedTools(sess.ID)
	if loaded["verify"] || !loaded["survey_repo"] {
		t.Fatalf("after revocation loaded=%v, want survey_repo active and verify withdrawn", loaded)
	}

	// 3. Fail over to a new provider/model: only still-permitted deferred tools promote.
	promoted := deps.OnModelFailover(ctx, sess, "anthropic-primary", "claude-sonnet-4-6", "openai-backup", "gpt-5")
	if !slices.Equal(promoted, []string{"web_search"}) {
		t.Fatalf("OnModelFailover promoted = %v, want [web_search]", promoted)
	}
	loaded = deps.LoadedTools(sess.ID)
	if !loaded["survey_repo"] || !loaded["web_search"] || loaded["verify"] || loaded["mcp_alpha"] {
		t.Fatalf("after failover loaded=%v, want survey_repo and web_search only", loaded)
	}
	sawFailover := false
	for _, ev := range ledger.ChangeEvents(sess.ID) {
		if ev.Kind == turnload.StandingChangeFailover && ev.Reason == string(turnload.ColdModelChanged) && slices.Equal(ev.Tools, []string{"web_search"}) {
			sawFailover = true
		}
	}
	if !sawFailover {
		t.Fatalf("expected failover boundary event promoting web_search, got %+v", ledger.ChangeEvents(sess.ID))
	}

	// 4. Nil Loading service behaves safely on optional standing callbacks.
	nilDeps := newContext(nil).Build()
	if got := nilDeps.ReconcileStandingTools(ctx, sess, permitted); got != nil {
		t.Fatalf("nil loading ReconcileStandingTools = %v, want nil", got)
	}
	if gotApplied, gotDeferred := nilDeps.ProposeSpeculativeTools(ctx, sess, map[string]float64{"web_search": 0.95}); gotApplied != nil || gotDeferred != nil {
		t.Fatalf("nil loading ProposeSpeculativeTools = (%v, %v), want (nil, nil)", gotApplied, gotDeferred)
	}
	if got := nilDeps.OnModelFailover(ctx, sess, "anthropic-primary", "claude-sonnet-4-6", "openai-backup", "gpt-5"); got != nil {
		t.Fatalf("nil loading OnModelFailover = %v, want nil", got)
	}
}
