package promptloop

import (
	"context"
	"encoding/json"
	"slices"
	"sort"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type mutableTestRegistry struct {
	mu      sync.RWMutex
	base    tools.ToolRegistry
	removed map[string]bool
}

func newMutableTestRegistry() *mutableTestRegistry {
	return &mutableTestRegistry{
		base:    tools.NewDefaultRegistry(),
		removed: map[string]bool{},
	}
}

func (r *mutableTestRegistry) remove(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.removed[name] = true
}

func (r *mutableTestRegistry) Register(name string, handler tools.ToolHandler) error {
	return r.base.Register(name, handler)
}

func (r *mutableTestRegistry) RegisterDefinition(def tools.Definition) error {
	return r.base.RegisterDefinition(def)
}

func (r *mutableTestRegistry) Definition(name string) (tools.Definition, bool) {
	r.mu.RLock()
	if r.removed[name] {
		r.mu.RUnlock()
		return tools.Definition{}, false
	}
	r.mu.RUnlock()
	return r.base.Definition(name)
}

func (r *mutableTestRegistry) Run(ctx context.Context, name string, args map[string]any, tctx tools.ToolContext) (string, error) {
	r.mu.RLock()
	if r.removed[name] {
		r.mu.RUnlock()
		return "", context.Canceled
	}
	r.mu.RUnlock()
	return r.base.Run(ctx, name, args, tctx)
}

func (r *mutableTestRegistry) List() []tools.ToolMeta {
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

type mutablePolicyStub struct {
	mu    sync.RWMutex
	metas []tools.ToolMeta
}

func (p *mutablePolicyStub) ListForPrompt(context.Context, *api.Session, string) []tools.ToolMeta {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return append([]tools.ToolMeta(nil), p.metas...)
}

func (*mutablePolicyStub) EvaluateInvoke(context.Context, *api.Session, string, map[string]any) error {
	return nil
}

func testStandingContract(name string) toolcontract.Contract {
	if c, ok := toolcontract.Lookup(name); ok {
		return c
	}
	return toolcontract.External("mcp:" + name)
}

func (p *mutablePolicyStub) revoke(names ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	drop := make(map[string]bool, len(names))
	for _, n := range names {
		drop[n] = true
	}
	kept := make([]tools.ToolMeta, 0, len(p.metas))
	for _, meta := range p.metas {
		if !drop[meta.Name] {
			kept = append(kept, meta)
		}
	}
	p.metas = kept
}

type failoverStubClient struct {
	providerID string
	model      string
}

func (c failoverStubClient) Complete(_ context.Context, _ modelcall.CompletionRequest) (*modelcall.Completion, error) {
	return &modelcall.Completion{Content: "ok", ProviderID: c.providerID, Model: c.model}, nil
}

func (c failoverStubClient) Stream(_ context.Context, _ modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	ch := make(chan modelcall.StreamChunk, 2)
	ch <- modelcall.StreamChunk{Content: "ok", ProviderID: c.providerID, Model: c.model}
	ch <- modelcall.StreamChunk{Done: true, FinishReason: "stop", ProviderID: c.providerID, Model: c.model}
	close(ch)
	return ch, nil
}

func reconcileWithLedger(ledger *turnload.Ledger, reg tools.ToolRegistry) func(context.Context, *api.Session, []tools.ToolMeta) []string {
	return func(_ context.Context, sess *api.Session, permitted []tools.ToolMeta) []string {
		if sess == nil {
			return nil
		}
		active := ledger.Active(sess.ID)
		deferred := ledger.DeferredSpeculative(sess.ID)
		if len(active) == 0 && len(deferred) == 0 {
			return nil
		}
		candidates := make(map[string]bool, len(active)+len(deferred))
		for name := range active {
			candidates[name] = true
		}
		for _, name := range deferred {
			candidates[name] = true
		}
		permittedSet := make(map[string]bool, len(permitted))
		for _, meta := range permitted {
			permittedSet[meta.Name] = true
		}
		var unavailable, revoked []string
		for name := range candidates {
			if _, ok := reg.Definition(name); !ok {
				unavailable = append(unavailable, name)
				continue
			}
			if !permittedSet[name] {
				revoked = append(revoked, name)
			}
		}
		var out []string
		if len(unavailable) > 0 {
			sort.Strings(unavailable)
			out = append(out, ledger.Withdraw(sess.ID, unavailable, turnload.WithdrawalUnavailability)...)
		}
		if len(revoked) > 0 {
			sort.Strings(revoked)
			out = append(out, ledger.Withdraw(sess.ID, revoked, turnload.WithdrawalPolicyRevocation)...)
		}
		sort.Strings(out)
		return out
	}
}

func offeredNames(metas []tools.ToolMeta) []string {
	names := make([]string, len(metas))
	for i, meta := range metas {
		names[i] = meta.Name
	}
	sort.Strings(names)
	return names
}

func TestCoordinatorWarmStandingDeferralWithdrawalAndExecutionDenial(t *testing.T) {
	ctx := context.Background()
	ledger := turnload.NewLedger()
	reg := newMutableTestRegistry()

	invoked := map[string]int{}
	registerTool := func(meta tools.ToolMeta) {
		meta.ArgsSchema = map[string]any{"type": "object"}
		name := meta.Name
		testutil.FailErr(t, "register "+name, reg.RegisterDefinition(tools.Definition{
			Meta:     meta,
			Contract: testStandingContract(name),
			Handler: func(_ context.Context, _ map[string]any, out tools.ToolContext) (string, error) {
				invoked[name]++
				if out.Effects.Out != nil {
					out.Effects.Out.OwnerInvoked = true
				}
				return "ran:" + name, nil
			},
		}))
	}

	metas := []tools.ToolMeta{
		{Name: "command", Description: "Run command"},
		{Name: "request_tools", Description: "Request deferred tools"},
		{Name: "survey_repo", Deferred: true, Description: "Survey repository"},
		{Name: "verify", Deferred: true, Description: "Run verification"},
		{Name: "code_rewrite", Deferred: true, Description: "Rewrite code"},
		{Name: "web_search", Deferred: true, Description: "Web search"},
		{Name: "mcp_alpha", Deferred: true, Source: tools.ToolSourceMCP, SourceID: "alpha", Description: "MCP alpha"},
		{Name: "mcp_beta", Deferred: true, Source: tools.ToolSourceMCP, SourceID: "beta", Description: "MCP beta"},
	}
	for _, meta := range metas {
		registerTool(meta)
	}
	policy := &mutablePolicyStub{metas: metas}

	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Tools:            reg,
			Policy:           policy,
			ProjectRootCount: func(context.Context, *api.Session) int { return 1 },
			LoadedTools:      ledger.Active,
			BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return history, nil
			},
			ContextSurfaceDeps: ContextSurfaceDeps{
				WebSearchEnabled:       func() bool { return true },
				ReconcileStandingTools: reconcileWithLedger(ledger, reg),
				ProposeSpeculativeTools: func(_ context.Context, sess *api.Session, proposed map[string]float64) ([]string, []string) {
					return ledger.AddSpeculative(sess.ID, proposed)
				},
				OnModelFailover: func(_ context.Context, sess *api.Session, fp, fm, tp, tm string) []string {
					return ledger.FailoverModel(sess.ID, fp, fm, tp, tm)
				},
			},
		},
	})

	sess := &api.Session{ID: "sess-e2e-warm", WorkspacePath: t.TempDir(), Mode: api.SessionModeAgent}
	loadable := []string{"survey_repo", "verify", "code_rewrite", "web_search", "mcp_alpha", "mcp_beta"}

	// Cold turn 1 opens with survey_repo, verify, mcp_alpha, mcp_beta.
	ledger.BeginTurn(sess.ID, turnload.TurnOpening{
		OpeningMessageID: "u1",
		Loadable:         loadable,
		Boundary:         turnload.Boundary{Cache: turnload.CacheCold, Reason: turnload.ColdFirstTurn},
	}, turnload.Decision{Tools: map[string]float64{"survey_repo": 0.9, "verify": 0.9, "mcp_alpha": 0.8, "mcp_beta": 0.8}})

	// Warm turn 2 opens with one turn-open speculative prediction (code_rewrite).
	ledger.BeginTurn(sess.ID, turnload.TurnOpening{
		OpeningMessageID: "u2",
		Loadable:         loadable,
		Boundary:         turnload.Boundary{Cache: turnload.CacheWarm},
	}, turnload.Decision{Tools: map[string]float64{"code_rewrite": 0.9}})

	st := &promptLoopTurnState{}
	turn1, err := loop.Model.buildTurnRequest(ctx, sess, sess.ID, nil, prompts.CoordinatorProfileID, 0, 12, false, st)
	testutil.FailErr(t, "buildTurnRequest 1", err)
	raw1, err := json.Marshal(turn1.Req.Tools)
	testutil.FailErr(t, "marshal tools 1", err)
	for _, want := range []string{"command", "survey_repo", "verify", "code_rewrite", "mcp_alpha", "mcp_beta"} {
		if !slices.Contains(offeredNames(turn1.Req.Tools), want) {
			t.Fatalf("turn1 missing standing tool %q: %v", want, offeredNames(turn1.Req.Tools))
		}
	}

	// Mid-turn speculative proposal via coordinator MUST defer and keep req.Tools byte-identical.
	applied, deferred := loop.ProposeSpeculativeTools(ctx, sess, map[string]float64{"web_search": 0.95})
	if len(applied) != 0 || !slices.Equal(deferred, []string{"web_search"}) {
		t.Fatalf("expected web_search deferred mid-turn, got applied=%v deferred=%v", applied, deferred)
	}
	turn2, err := loop.Model.buildTurnRequest(ctx, sess, sess.ID, nil, prompts.CoordinatorProfileID, 1, 12, false, st)
	testutil.FailErr(t, "buildTurnRequest 2", err)
	raw2, err := json.Marshal(turn2.Req.Tools)
	testutil.FailErr(t, "marshal tools 2", err)
	if string(raw1) != string(raw2) {
		t.Fatalf("standing tools changed mid-turn after deferred speculative addition:\nbefore=%s\nafter=%s", raw1, raw2)
	}
	if slices.Contains(offeredNames(turn2.Req.Tools), "web_search") {
		t.Fatal("deferred speculative tool web_search must not be offered mid-turn")
	}

	// Two consecutive unavailability events (mcp_alpha, then mcp_beta) + one policy revocation (edit)
	// within the same warm turn MUST take effect immediately on the next send and deny execution.
	reg.remove("mcp_alpha")
	policy.revoke("mcp_alpha")
	turn3, err := loop.Model.buildTurnRequest(ctx, sess, sess.ID, nil, prompts.CoordinatorProfileID, 2, 12, false, st)
	testutil.FailErr(t, "buildTurnRequest after mcp_alpha unavailable", err)
	if slices.Contains(offeredNames(turn3.Req.Tools), "mcp_alpha") {
		t.Fatalf("unavailable mcp_alpha still offered: %v", offeredNames(turn3.Req.Tools))
	}

	reg.remove("mcp_beta")
	policy.revoke("mcp_beta")
	turn4, err := loop.Model.buildTurnRequest(ctx, sess, sess.ID, nil, prompts.CoordinatorProfileID, 3, 12, false, st)
	testutil.FailErr(t, "buildTurnRequest after mcp_beta unavailable", err)
	if slices.Contains(offeredNames(turn4.Req.Tools), "mcp_beta") {
		t.Fatalf("unavailable mcp_beta still offered: %v", offeredNames(turn4.Req.Tools))
	}

	policy.revoke("verify")
	turn5, err := loop.Model.buildTurnRequest(ctx, sess, sess.ID, nil, prompts.CoordinatorProfileID, 4, 12, false, st)
	testutil.FailErr(t, "buildTurnRequest after verify policy revocation", err)
	if slices.Contains(offeredNames(turn5.Req.Tools), "verify") {
		t.Fatalf("policy-revoked verify still offered: %v", offeredNames(turn5.Req.Tools))
	}
	if c := ledger.TurnCounters(sess.ID); c.SpeculativeDecisions != 1 || c.MandatoryWithdrawals != 3 {
		t.Fatalf("withdrawals must be counted independently of speculative decisions: %+v", c)
	}

	// Attempting to execute revoked/unavailable tools on the subsequent send MUST be denied!
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: prompts.CoordinatorProfileID},
		Turn: tools.InvocationTurn{
			TurnSurfaceID:        turn5.SurfaceID,
			TurnToolPlan:         turn5.ToolPlan,
			TurnOfferedToolNames: slices.Clone(st.offeredToolNames),
		},
	}
	for _, denied := range []string{"verify", "mcp_alpha", "mcp_beta"} {
		res := loop.Tools.executeToolCall(ctx, sess, sess.ID, "run", nil, api.ToolCall{ID: "tc-" + denied, Name: denied, Args: map[string]any{}}, tctx, nil, 0, "a1", api.CoordinatorRunContext{})
		if res.succeeded() || res.facts.PrimaryCode() != "TOOL_NOT_OFFERED" {
			t.Fatalf("revoked tool %q must be denied with TOOL_NOT_OFFERED, got outcome=%s code=%q", denied, res.facts.Outcome, res.facts.PrimaryCode())
		}
		if invoked[denied] != 0 {
			t.Fatalf("revoked tool %q handler must never run, invoked=%d", denied, invoked[denied])
		}
	}

	// Explicit request_tools grant (web_search) takes effect immediately, while revoked verify is refused.
	ledger.Activate(sess.ID, []string{"web_search", "verify"}, "need web lookup")
	turn6, err := loop.Model.buildTurnRequest(ctx, sess, sess.ID, nil, prompts.CoordinatorProfileID, 5, 12, false, st)
	testutil.FailErr(t, "buildTurnRequest after request_tools", err)
	if !slices.Contains(offeredNames(turn6.Req.Tools), "web_search") {
		t.Fatalf("explicitly requested web_search must be offered on next send: %v", offeredNames(turn6.Req.Tools))
	}
	if slices.Contains(offeredNames(turn6.Req.Tools), "verify") {
		t.Fatalf("policy-revoked verify must never be resurrected by request_tools: %v", offeredNames(turn6.Req.Tools))
	}
	tctx6 := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: prompts.CoordinatorProfileID},
		Turn: tools.InvocationTurn{
			TurnSurfaceID:        turn6.SurfaceID,
			TurnToolPlan:         turn6.ToolPlan,
			TurnOfferedToolNames: slices.Clone(st.offeredToolNames),
		},
	}
	okRes := loop.Tools.executeToolCall(ctx, sess, sess.ID, "run", nil, api.ToolCall{ID: "tc-web", Name: "web_search", Args: map[string]any{}}, tctx6, nil, 0, "a2", api.CoordinatorRunContext{})
	if !okRes.succeeded() || invoked["web_search"] != 1 {
		t.Fatalf("explicitly granted web_search must execute: outcome=%s invoked=%d", okRes.facts.Outcome, invoked["web_search"])
	}

	// Revoking the LAST loadable tool keeps loadable set authoritatively empty, omits from offer,
	// blocks Activate resurrection, and denies execution.
	policy.revoke("survey_repo", "code_rewrite", "web_search")
	turn7, err := loop.Model.buildTurnRequest(ctx, sess, sess.ID, nil, prompts.CoordinatorProfileID, 6, 12, false, st)
	testutil.FailErr(t, "buildTurnRequest after revoking last loadable tool", err)
	ledger.Activate(sess.ID, []string{"web_search"}, "try resurrect last tool")
	turn8, err := loop.Model.buildTurnRequest(ctx, sess, sess.ID, nil, prompts.CoordinatorProfileID, 7, 12, false, st)
	testutil.FailErr(t, "buildTurnRequest after resurrect attempt", err)
	for _, gone := range []string{"survey_repo", "code_rewrite", "web_search"} {
		if slices.Contains(offeredNames(turn7.Req.Tools), gone) || slices.Contains(offeredNames(turn8.Req.Tools), gone) {
			t.Fatalf("revoked last loadable tool %q must stay absent from offered tools", gone)
		}
	}
	tctx8 := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: prompts.CoordinatorProfileID},
		Turn: tools.InvocationTurn{
			TurnSurfaceID:        turn8.SurfaceID,
			TurnToolPlan:         turn8.ToolPlan,
			TurnOfferedToolNames: slices.Clone(st.offeredToolNames),
		},
	}
	lastRes := loop.Tools.executeToolCall(ctx, sess, sess.ID, "run", nil, api.ToolCall{ID: "tc-last", Name: "web_search", Args: map[string]any{}}, tctx8, nil, 0, "a3", api.CoordinatorRunContext{})
	if lastRes.succeeded() || lastRes.facts.PrimaryCode() != "TOOL_NOT_OFFERED" {
		t.Fatalf("last revoked tool must be denied at execution, got outcome=%s code=%q", lastRes.facts.Outcome, lastRes.facts.PrimaryCode())
	}
	if invoked["web_search"] != 1 {
		t.Fatalf("web_search invocation count must remain unchanged after final revocation denial, got %d", invoked["web_search"])
	}

	// Authoritative empty offer (e.g. when every tool is withheld or prose-only final turn)
	// must stay non-nil through slices.Clone (matching batch.go) and deny execution.
	st.stampOfferedToolNames(nil)
	emptyTctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: prompts.CoordinatorProfileID},
		Turn: tools.InvocationTurn{
			TurnSurfaceID:        turn8.SurfaceID,
			TurnToolPlan:         turn8.ToolPlan,
			TurnOfferedToolNames: slices.Clone(st.offeredToolNames),
		},
	}
	if emptyTctx.Turn.TurnOfferedToolNames == nil || len(emptyTctx.Turn.TurnOfferedToolNames) != 0 {
		t.Fatalf("authoritative empty offer must be non-nil empty slice, got %#v", emptyTctx.Turn.TurnOfferedToolNames)
	}
	emptyRes := loop.Tools.executeToolCall(ctx, sess, sess.ID, "run", nil, api.ToolCall{ID: "tc-empty", Name: "web_search", Args: map[string]any{}}, emptyTctx, nil, 0, "a4", api.CoordinatorRunContext{})
	if emptyRes.succeeded() || emptyRes.facts.PrimaryCode() != "TOOL_NOT_OFFERED" {
		t.Fatalf("authoritative empty offer must deny execution with TOOL_NOT_OFFERED, got outcome=%s code=%q", emptyRes.facts.Outcome, emptyRes.facts.PrimaryCode())
	}
	if invoked["web_search"] != 1 {
		t.Fatalf("web_search invocation count must remain unchanged after empty-offer denial, got %d", invoked["web_search"])
	}
}

func TestCoordinatorWarmStandingMidTurnFailoverAndTurnOpenPromotion(t *testing.T) {
	ctx := context.Background()
	ledger := turnload.NewLedger()
	reg := newMutableTestRegistry()
	metas := []tools.ToolMeta{
		{Name: "read", Description: "Read file", ArgsSchema: map[string]any{"type": "object"}},
		{Name: "request_tools", Description: "Request tools", ArgsSchema: map[string]any{"type": "object"}},
		{Name: "command", Deferred: true, Description: "Run command", ArgsSchema: map[string]any{"type": "object"}},
		{Name: "web_search", Deferred: true, Description: "Web search", ArgsSchema: map[string]any{"type": "object"}},
	}
	for _, meta := range metas {
		testutil.FailErr(t, "register "+meta.Name, reg.RegisterDefinition(tools.Definition{
			Meta:     meta,
			Contract: testStandingContract(meta.Name),
			Handler:  func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "ok", nil },
		}))
	}
	policy := &mutablePolicyStub{metas: metas}

	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Tools:            reg,
			Policy:           policy,
			Limits:           func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
			ProjectRootCount: func(context.Context, *api.Session) int { return 1 },
			LoadedTools:      ledger.Active,
			BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return history, nil
			},
			ContextSurfaceDeps: ContextSurfaceDeps{
				WebSearchEnabled:       func() bool { return true },
				ReconcileStandingTools: reconcileWithLedger(ledger, reg),
				ProposeSpeculativeTools: func(_ context.Context, sess *api.Session, proposed map[string]float64) ([]string, []string) {
					return ledger.AddSpeculative(sess.ID, proposed)
				},
				OnModelFailover: func(_ context.Context, sess *api.Session, fp, fm, tp, tm string) []string {
					return ledger.FailoverModel(sess.ID, fp, fm, tp, tm)
				},
			},
		},
		Model: ModelDeps{
			LLM: failoverStubClient{providerID: "openai-backup", model: "gpt-5"},
		},
	})

	sess := &api.Session{
		ID:            "sess-failover",
		WorkspacePath: t.TempDir(),
		Mode:          api.SessionModeAgent,
		ProviderID:    "anthropic-primary",
		Model:         "claude-sonnet-4-6",
	}
	loadable := []string{"command", "web_search"}

	// Part A: warm turn defers web_search, then next warm turn open promotes it.
	ledger.BeginTurn(sess.ID, turnload.TurnOpening{
		OpeningMessageID: "u1",
		Loadable:         loadable,
		Boundary:         turnload.Boundary{Cache: turnload.CacheCold, Reason: turnload.ColdFirstTurn},
	}, turnload.Decision{Tools: map[string]float64{"command": 0.9}})
	ledger.BeginTurn(sess.ID, turnload.TurnOpening{
		OpeningMessageID: "u2",
		Loadable:         loadable,
		Boundary:         turnload.Boundary{Cache: turnload.CacheWarm},
	}, turnload.Decision{})

	_, deferred := loop.ProposeSpeculativeTools(ctx, sess, map[string]float64{"web_search": 0.9})
	if !slices.Equal(deferred, []string{"web_search"}) {
		t.Fatalf("expected web_search deferred, got %v", deferred)
	}
	st := &promptLoopTurnState{}
	midTurn, err := loop.Model.buildTurnRequest(ctx, sess, sess.ID, nil, prompts.CoordinatorProfileID, 0, 8, false, st)
	testutil.FailErr(t, "mid-turn build", err)
	if slices.Contains(offeredNames(midTurn.Req.Tools), "web_search") {
		t.Fatal("deferred web_search must remain absent mid-turn")
	}
	// Next warm turn open promotes web_search.
	ledger.BeginTurn(sess.ID, turnload.TurnOpening{
		OpeningMessageID: "u3",
		Loadable:         loadable,
		Boundary:         turnload.Boundary{Cache: turnload.CacheWarm},
	}, turnload.Decision{})
	nextOpen, err := loop.Model.buildTurnRequest(ctx, sess, sess.ID, nil, prompts.CoordinatorProfileID, 0, 8, false, st)
	testutil.FailErr(t, "next turn open build", err)
	if !slices.Contains(offeredNames(nextOpen.Req.Tools), "web_search") {
		t.Fatalf("deferred web_search must promote on next turn open: %v", offeredNames(nextOpen.Req.Tools))
	}

	// Part B: mid-turn failover during completeStream promotes deferred speculative tools
	// and records a typed StandingChangeFailover event.
	sess2 := &api.Session{
		ID:            "sess-failover-midturn",
		WorkspacePath: t.TempDir(),
		Mode:          api.SessionModeAgent,
		ProviderID:    "anthropic-primary",
		Model:         "claude-sonnet-4-6",
	}
	ledger.BeginTurn(sess2.ID, turnload.TurnOpening{
		OpeningMessageID: "u1",
		Loadable:         loadable,
		Boundary:         turnload.Boundary{Cache: turnload.CacheCold, Reason: turnload.ColdFirstTurn},
	}, turnload.Decision{Tools: map[string]float64{"command": 0.9}})
	ledger.BeginTurn(sess2.ID, turnload.TurnOpening{
		OpeningMessageID: "u2",
		Loadable:         loadable,
		Boundary:         turnload.Boundary{Cache: turnload.CacheWarm},
	}, turnload.Decision{})
	_, deferred2 := loop.ProposeSpeculativeTools(ctx, sess2, map[string]float64{"web_search": 0.9})
	if !slices.Equal(deferred2, []string{"web_search"}) {
		t.Fatalf("expected web_search deferred on sess2, got %v", deferred2)
	}

	st2 := &promptLoopTurnState{}
	// completeStream sees initial route anthropic-primary/claude-sonnet-4-6 fail over to openai-backup/gpt-5.
	comp, _, err := loop.Model.completeStream(ctx, sess2, sess2.ID, nil, prompts.CoordinatorProfileID, 0, 8, false, st2, nil)
	testutil.FailErr(t, "completeStream failover", err)
	if comp.ProviderID != "openai-backup" || comp.Model != "gpt-5" {
		t.Fatalf("unexpected failover completion route: %s/%s", comp.ProviderID, comp.Model)
	}

	// Subsequent send on the failed-over route offers the promoted web_search tool.
	afterFailover, err := loop.Model.buildTurnRequest(ctx, sess2, sess2.ID, nil, prompts.CoordinatorProfileID, 1, 8, false, st2)
	testutil.FailErr(t, "buildTurnRequest after failover", err)
	if !slices.Contains(offeredNames(afterFailover.Req.Tools), "web_search") {
		t.Fatalf("mid-turn failover must promote deferred web_search for subsequent send: %v", offeredNames(afterFailover.Req.Tools))
	}
	sawFailover := false
	for _, ev := range ledger.ChangeEvents(sess2.ID) {
		if ev.Kind == turnload.StandingChangeFailover && ev.Reason == string(turnload.ColdModelChanged) {
			sawFailover = true
		}
	}
	if !sawFailover {
		t.Fatalf("expected typed StandingChangeFailover event after mid-turn failover: %+v", ledger.ChangeEvents(sess2.ID))
	}
}

// TestClosedSurfacePolicyRevocationWithdrawsStillRegisteredNonCatalogTool proves:
//   - On a closed coordinator surface (implement_park, where request_tools is not offered
//     by default), an activated non-catalog MCP tool that remains policy-permitted stays
//     offered, whereas a policy-revoked, still-registered non-catalog MCP tool is
//     withdrawn immediately, absent from req.Tools on the next send, cannot be resurrected
//     via Activate, and is denied at executeToolCall with TOOL_NOT_OFFERED.
//   - On an open-world surface, a policy-revoked, still-registered AlwaysLoad MCP tool
//     is also withdrawn immediately and never re-added by liveMCPMetas.
func TestClosedSurfacePolicyRevocationWithdrawsStillRegisteredNonCatalogTool(t *testing.T) {
	ctx := context.Background()
	ledger := turnload.NewLedger()
	reg := newMutableTestRegistry()

	invoked := map[string]int{}
	registerMCP := func(name string, alwaysLoad bool) tools.ToolMeta {
		meta := tools.ToolMeta{
			Name:        name,
			Deferred:    !alwaysLoad,
			AlwaysLoad:  alwaysLoad,
			Source:      tools.ToolSourceMCP,
			SourceID:    name,
			Description: "MCP " + name,
			ArgsSchema:  map[string]any{"type": "object"},
		}
		testutil.FailErr(t, "register "+name, reg.RegisterDefinition(tools.Definition{
			Meta:     meta,
			Contract: toolcontract.External("mcp:" + name),
			Handler: func(_ context.Context, _ map[string]any, out tools.ToolContext) (string, error) {
				invoked[name]++
				if out.Effects.Out != nil {
					out.Effects.Out.OwnerInvoked = true
				}
				return "ran:" + name, nil
			},
		}))
		return meta
	}

	mcpPermitted := registerMCP("mcp_github_permitted", false)
	mcpRevoked := registerMCP("mcp_github_revoked", false)
	mcpAlwaysRevoked := registerMCP("mcp_always_revoked", true)
	baseMetas := []tools.ToolMeta{
		{Name: "read", Description: "Read file", ArgsSchema: map[string]any{"type": "object"}},
		{Name: "request_tools", Description: "Request tools", ArgsSchema: map[string]any{"type": "object"}},
		{Name: "wait", Description: "Wait", ArgsSchema: map[string]any{"type": "object"}},
		mcpPermitted,
		mcpRevoked,
		mcpAlwaysRevoked,
	}
	for _, meta := range baseMetas[:3] {
		testutil.FailErr(t, "register "+meta.Name, reg.RegisterDefinition(tools.Definition{
			Meta:     meta,
			Contract: testStandingContract(meta.Name),
			Handler:  func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "ok", nil },
		}))
	}
	policy := &mutablePolicyStub{metas: baseMetas}

	// Closed surface: implement_park (workers in flight, no request_tools offered by default).
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Tools:            reg,
			Policy:           policy,
			ProjectRootCount: func(context.Context, *api.Session) int { return 1 },
			LoadedTools:      ledger.Active,
			BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return history, nil
			},
			ContextSurfaceDeps: ContextSurfaceDeps{
				ReconcileStandingTools: reconcileWithLedger(ledger, reg),
			},
		},
	})

	sess := &api.Session{ID: "sess-closed-revoke", WorkspacePath: t.TempDir(), Mode: api.SessionModeAgent}
	loadable := []string{"mcp_github_permitted", "mcp_github_revoked", "mcp_always_revoked"}
	ledger.BeginTurn(sess.ID, turnload.TurnOpening{
		OpeningMessageID: "u1",
		Loadable:         loadable,
		Boundary:         turnload.Boundary{Cache: turnload.CacheCold, Reason: turnload.ColdFirstTurn},
	}, turnload.Decision{Tools: map[string]float64{"mcp_github_permitted": 0.9, "mcp_github_revoked": 0.9, "mcp_always_revoked": 0.9}})

	// Force closed surface (implement_park) via CoordinatorTurnFrame with workers in flight.
	parkFrame := inject.CoordinatorTurnFrame{
		RunContext: api.CoordinatorRunContext{WorkflowID: "implement", CurrentPhase: "work"},
		SessionState: &surface.ImplementSessionState{
			WorkersInFlight: 1,
		},
	}
	st := &promptLoopTurnState{
		coordinatorFrame:      parkFrame,
		coordinatorFrameReady: true,
	}

	// Before revocation: both permitted non-catalog tools are offered on the closed surface.
	beforeTurn, err := loop.Model.buildTurnRequest(ctx, sess, sess.ID, nil, prompts.CoordinatorProfileID, 0, 8, false, st)
	testutil.FailErr(t, "buildTurnRequest before revocation", err)
	if beforeTurn.ToolPlan.Immediate("request_tools") {
		t.Fatalf("expected closed surface without request_tools, got surface=%q", beforeTurn.SurfaceID)
	}
	for _, want := range []string{"mcp_github_permitted", "mcp_github_revoked"} {
		if !slices.Contains(offeredNames(beforeTurn.Req.Tools), want) {
			t.Fatalf("expected %q offered before revocation on closed surface, got %v", want, offeredNames(beforeTurn.Req.Tools))
		}
	}

	// Policy revokes mcp_github_revoked and mcp_always_revoked while BOTH remain registered in reg!
	policy.revoke("mcp_github_revoked", "mcp_always_revoked")
	if _, stillRegistered := reg.Definition("mcp_github_revoked"); !stillRegistered {
		t.Fatal("test invariant: mcp_github_revoked must remain registered in registry")
	}

	// Next send on the closed surface MUST immediately withdraw mcp_github_revoked while keeping mcp_github_permitted.
	afterTurn, err := loop.Model.buildTurnRequest(ctx, sess, sess.ID, nil, prompts.CoordinatorProfileID, 1, 8, false, st)
	testutil.FailErr(t, "buildTurnRequest after closed-surface revocation", err)
	afterNames := offeredNames(afterTurn.Req.Tools)
	if !slices.Contains(afterNames, "mcp_github_permitted") {
		t.Fatalf("still-permitted mcp_github_permitted must remain offered: %v", afterNames)
	}
	if slices.Contains(afterNames, "mcp_github_revoked") || slices.Contains(afterNames, "mcp_always_revoked") {
		t.Fatalf("revoked still-registered non-catalog tools leaked into req.Tools: %v", afterNames)
	}
	if ledger.Active(sess.ID)["mcp_github_revoked"] || ledger.Loadable(sess.ID, "mcp_github_revoked") {
		t.Fatal("revoked non-catalog tool must be withdrawn from ledger standing and loadable sets")
	}

	// Attempting to resurrect via Activate MUST be denied.
	ledger.Activate(sess.ID, []string{"mcp_github_revoked"}, "try resurrect revoked mcp")
	if ledger.Active(sess.ID)["mcp_github_revoked"] {
		t.Fatal("revoked non-catalog tool must never be resurrected by Activate")
	}

	// Attempting to execute the revoked tool on the subsequent send MUST be denied with TOOL_NOT_OFFERED.
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: prompts.CoordinatorProfileID},
		Turn: tools.InvocationTurn{
			TurnSurfaceID:        afterTurn.SurfaceID,
			TurnToolPlan:         afterTurn.ToolPlan,
			TurnOfferedToolNames: slices.Clone(st.offeredToolNames),
		},
	}
	deniedRes := loop.Tools.executeToolCall(ctx, sess, sess.ID, "run", nil, api.ToolCall{ID: "tc-revoked-mcp", Name: "mcp_github_revoked", Args: map[string]any{}}, tctx, nil, 0, "a1", api.CoordinatorRunContext{})
	if deniedRes.succeeded() || deniedRes.facts.PrimaryCode() != "TOOL_NOT_OFFERED" {
		t.Fatalf("revoked non-catalog tool must be denied with TOOL_NOT_OFFERED, got outcome=%s code=%q", deniedRes.facts.Outcome, deniedRes.facts.PrimaryCode())
	}
	if invoked["mcp_github_revoked"] != 0 {
		t.Fatalf("revoked non-catalog tool handler must never run, invoked=%d", invoked["mcp_github_revoked"])
	}

	// Also verify open-world surface does not re-add revoked AlwaysLoad MCP via liveMCPMetas.
	openState := &promptLoopTurnState{}
	openTurn, err := loop.Model.buildTurnRequest(ctx, sess, sess.ID, nil, prompts.CoordinatorProfileID, 0, 8, false, openState)
	testutil.FailErr(t, "buildTurnRequest on open-world surface", err)
	if slices.Contains(offeredNames(openTurn.Req.Tools), "mcp_always_revoked") {
		t.Fatalf("revoked AlwaysLoad MCP must not be re-added by liveMCPMetas: %v", offeredNames(openTurn.Req.Tools))
	}
}
