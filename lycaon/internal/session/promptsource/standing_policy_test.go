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
	"github.com/lycaon/lycaon/internal/policycode"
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
	"github.com/lycaon/lycaon/internal/toolsurface"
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
		return &rules.RuleOutcome{Allowed: false, Code: policycode.ToolNotOffered}, nil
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
		{Name: "scan_query", Deferred: true, Description: "Source history"},
		{Name: "read_findings", Deferred: true, Description: "Read findings"},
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
	loadable := []string{"scan_query", "read_findings", "web_search", "mcp_alpha", "mcp_beta"}
	ledger.BeginTurn(sess.ID, turnload.TurnOpening{
		OpeningMessageID: "u1",
		Identities:       map[string]string{"mcp_alpha": "mcp:alpha", "mcp_beta": "mcp:beta"},
		Loadable:         loadable,
		Boundary:         turnload.Boundary{Cache: turnload.CacheCold, Reason: turnload.ColdFirstTurn},
	}, turnload.Decision{Tools: map[string]float64{"scan_query": 0.9, "read_findings": 0.9, "mcp_alpha": 0.8, "mcp_beta": 0.8}})
	ledger.BeginTurn(sess.ID, turnload.TurnOpening{
		OpeningMessageID: "u2",
		Identities:       map[string]string{"mcp_alpha": "mcp:alpha", "mcp_beta": "mcp:beta"},
		Loadable:         loadable,
		Boundary:         turnload.Boundary{Cache: turnload.CacheWarm},
	}, turnload.Decision{})

	client := &scriptedStandingClient{}
	var transcript []api.Message
	loop := promptloop.NewPromptLoop(promptloop.PromptLoopDeps{
		Context: promptloop.ContextDeps{
			Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
				return settings.DefaultSessionLimits(), nil
			},
			Tools:  reg,
			Policy: policyEngine,
			ResolveEffectiveMode: func(context.Context, string) (store.RootAuthority, error) {
				return store.RootAuthority{RootSessionID: sess.ID, Mode: api.SessionModeAgent, Started: true}, nil
			},
			HostFacts: func(context.Context, *api.Session, string) (prompts.HostFacts, error) {
				profiles, err := sandbox.LoadToolProfiles()
				if err != nil {
					return prompts.HostFacts{}, err
				}
				return prompts.HostFacts{SessionMode: string(api.SessionModeAgent), Profiles: profiles, RootCount: 1, WebSearch: true}, nil
			},
			BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return history, nil
			},
			ProjectRootCount: func(context.Context, *api.Session) (int, error) { return 1, nil },
			LoadedTools:      loadingSvc.LoadedTools,
			ContextSurfaceDeps: promptloop.ContextSurfaceDeps{
				WebSearchEnabled: func() bool { return true },
				ReconcileStandingTools: func(ctx context.Context, s *api.Session, permitted []tools.ToolMeta, plan toolsurface.Plan) {
					loadingSvc.ReconcileStandingTools(ctx, s, permitted, plan, reg)
				},
				OnModelFailover: loadingSvc.RecordModelFailover,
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

func TestProductionPromptLoopStandingPolicyReconciliationAndDenials(t *testing.T) {
	ctx := context.Background()
	h := newProdStandingHarness(t)

	h.client.onRound = func(round int, _ modelcall.CompletionRequest) (modelcall.Completion, error) {
		switch round {
		case 0:
			h.reg.remove("mcp_alpha")
			h.lister.revoke("read_findings", "mcp_beta")
			return modelcall.Completion{
				ProviderID: "anthropic-primary",
				Model:      "claude-sonnet-4-6",
				ToolCalls:  []api.ToolCall{{ID: "c1", Name: "scan_query", Args: map[string]any{}}},
			}, nil
		case 1:
			return modelcall.Completion{
				ProviderID: "openai-backup",
				Model:      "gpt-5",
				ToolCalls: []api.ToolCall{
					{ID: "c2", Name: "read_findings", Args: map[string]any{}},
					{ID: "c3", Name: "mcp_beta", Args: map[string]any{}},
				},
			}, nil
		default:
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
	for _, want := range []string{"scan_query", "read_findings", "mcp_alpha", "mcp_beta"} {
		if !slices.Contains(h.client.offered[0], want) {
			t.Fatalf("round 0 missing %q: %v", want, h.client.offered[0])
		}
	}
	if slices.Contains(h.client.offered[0], "web_search") {
		t.Fatalf("round 0 should not offer web_search: %v", h.client.offered[0])
	}
	for _, absent := range []string{"mcp_alpha", "mcp_beta", "read_findings", "web_search"} {
		if slices.Contains(h.client.offered[1], absent) {
			t.Fatalf("round 1 leaked %q into req.Tools: %v", absent, h.client.offered[1])
		}
	}
	for _, absent := range []string{"mcp_alpha", "mcp_beta", "read_findings", "web_search"} {
		if slices.Contains(h.client.offered[2], absent) {
			t.Fatalf("round 2 after failover leaked revoked %q: %v", absent, h.client.offered[2])
		}
	}
	if h.invoked["scan_query"] != 1 {
		t.Fatalf("expected survey_repo invoked once, got %d", h.invoked["scan_query"])
	}
	if h.invoked["read_findings"] != 0 || h.invoked["mcp_beta"] != 0 || h.invoked["mcp_alpha"] != 0 {
		t.Fatalf("revoked/unavailable tools must never execute: %v", h.invoked)
	}
	if err := h.policyEngine.EvaluateInvoke(ctx, h.sess, "read_findings", nil); err == nil {
		t.Fatal("production toolpolicy.Engine.EvaluateInvoke must deny revoked read_findings")
	}
	if err := h.policyEngine.EvaluateInvoke(ctx, h.sess, "mcp_beta", nil); err == nil {
		t.Fatal("production toolpolicy.Engine.EvaluateInvoke must deny revoked mcp_beta")
	}
	for _, name := range []string{"mcp_alpha", "mcp_beta", "read_findings"} {
		if h.ledger.Loadable(h.sess.ID, name) {
			t.Fatalf("%s can still be activated", name)
		}
	}
}

func TestContextBuildWiresStandingToolCallbacks(t *testing.T) {
	ctx := t.Context()
	ledger := turnload.NewLedger()
	reg := newProdTestRegistry()
	for _, meta := range []tools.ToolMeta{
		{Name: "scan_query", Deferred: true, Description: "Source history"},
		{Name: "read_findings", Deferred: true, Description: "Read findings"},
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
	loadable := []string{"scan_query", "read_findings", "web_search", "mcp_alpha"}
	ledger.BeginTurn(sess.ID, turnload.TurnOpening{
		OpeningMessageID: "u1",
		Loadable:         loadable,
		Boundary:         turnload.Boundary{Cache: turnload.CacheCold, Reason: turnload.ColdFirstTurn},
	}, turnload.Decision{Tools: map[string]float64{"scan_query": 0.9, "read_findings": 0.9}})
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

	loaded := deps.LoadedTools(sess.ID)
	if loaded["web_search"] || loaded["mcp_alpha"] {
		t.Fatalf("unrequested tools unexpectedly loaded, loaded=%v", loaded)
	}

	permitted := []tools.ToolMeta{
		{Name: "scan_query"},
		{Name: "web_search"},
	}
	deps.ReconcileStandingTools(ctx, sess, permitted, toolsurface.Compile(nil, []string{"scan_query", "web_search"}))
	loaded = deps.LoadedTools(sess.ID)
	if loaded["read_findings"] || !loaded["scan_query"] {
		t.Fatalf("after revocation loaded=%v, want scan_query active and read_findings withdrawn", loaded)
	}

	deps.OnModelFailover(ctx, sess, sess.ProviderID, sess.Model, "openai-backup", "gpt-5")
	ledger.Activate(sess.ID, []string{"read_findings", "web_search"}, "research")
	loaded = deps.LoadedTools(sess.ID)
	if loaded["read_findings"] || !loaded["web_search"] || !loaded["scan_query"] {
		t.Fatalf("invalid grant after failover: %v", loaded)
	}
}
