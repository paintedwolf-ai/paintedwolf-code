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
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/loading"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsurface"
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

func (p *mutablePolicyStub) ListForPrompt(context.Context, *api.Session, string) ([]tools.ToolMeta, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return append([]tools.ToolMeta(nil), p.metas...), nil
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

func (p *mutablePolicyStub) rebind(name, sourceID string, alwaysLoad bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.metas {
		if p.metas[i].Name == name {
			p.metas[i].SourceID = sourceID
			p.metas[i].AlwaysLoad = alwaysLoad
			p.metas[i].Deferred = !alwaysLoad
		}
	}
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

func reconcileWithLedger(ledger *turnload.Ledger, reg tools.ToolRegistry) func(context.Context, *api.Session, []tools.ToolMeta, toolsurface.Plan) {
	svc := &loading.Service{Ledger: ledger}
	return func(ctx context.Context, sess *api.Session, permitted []tools.ToolMeta, plan toolsurface.Plan) {
		svc.ReconcileStandingTools(ctx, sess, permitted, plan, reg)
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

type warmStandingHarness struct {
	ledger  *turnload.Ledger
	reg     *mutableTestRegistry
	policy  *mutablePolicyStub
	loop    *PromptLoop
	sess    *api.Session
	st      *promptLoopTurnState
	invoked map[string]int
}

func newWarmStandingHarness(t *testing.T) *warmStandingHarness {
	t.Helper()
	ledger := turnload.NewLedger()
	reg := newMutableTestRegistry()
	invoked := map[string]int{}
	metas := []tools.ToolMeta{
		{Name: "command", Description: "Run command"},
		{Name: "request_tools", Description: "Request deferred tools"},
		{Name: "render_view", Deferred: true, Description: "Render a view"},
		{Name: "view_image", Deferred: true, Description: "View an image"},
		{Name: "restore_version", Deferred: true, Description: "Restore a version"},
		{Name: "web_search", Deferred: true, Description: "Web search"},
		{Name: "mcp_alpha", Deferred: true, Source: tools.ToolSourceMCP, SourceID: "alpha", Description: "MCP alpha"},
		{Name: "mcp_beta", Deferred: true, Source: tools.ToolSourceMCP, SourceID: "beta", Description: "MCP beta"},
	}
	for _, meta := range metas {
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
	policy := &mutablePolicyStub{metas: metas}
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Tools:            reg,
			Policy:           policy,
			ProjectRootCount: func(context.Context, *api.Session) (int, error) { return 1, nil },
			LoadedTools:      ledger.Active,
			BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return history, nil
			},
			ContextSurfaceDeps: ContextSurfaceDeps{
				WebSearchEnabled:       func() bool { return true },
				ReconcileStandingTools: reconcileWithLedger(ledger, reg),
			},
		},
	})
	sess := &api.Session{ID: "sess-e2e-warm", WorkspacePath: t.TempDir(), Mode: api.SessionModeAgent}
	loadable := []string{"render_view", "view_image", "restore_version", "web_search", "mcp_alpha", "mcp_beta"}
	ledger.BeginTurn(sess.ID, turnload.TurnOpening{
		OpeningMessageID: "u1",
		Identities:       map[string]string{"mcp_alpha": "mcp:alpha", "mcp_beta": "mcp:beta"},
		Loadable:         loadable,
		Boundary:         turnload.Boundary{Cache: turnload.CacheCold, Reason: turnload.ColdFirstTurn},
	}, turnload.Decision{Tools: map[string]float64{"render_view": 0.9, "view_image": 0.9, "mcp_alpha": 0.8, "mcp_beta": 0.8}})
	ledger.BeginTurn(sess.ID, turnload.TurnOpening{
		OpeningMessageID: "u2",
		Identities:       map[string]string{"mcp_alpha": "mcp:alpha", "mcp_beta": "mcp:beta"},
		Loadable:         loadable,
		Boundary:         turnload.Boundary{Cache: turnload.CacheWarm},
	}, turnload.Decision{Tools: map[string]float64{"restore_version": 0.9}})
	return &warmStandingHarness{
		ledger:  ledger,
		reg:     reg,
		policy:  policy,
		loop:    loop,
		sess:    sess,
		st:      &promptLoopTurnState{},
		invoked: invoked,
	}
}

func (h *warmStandingHarness) buildTurn(t *testing.T, iter int, label string) coordinatorTurnRequest {
	t.Helper()
	turn, err := h.loop.Model.buildTurnRequest(context.Background(), h.sess, h.sess.ID, nil, prompts.CoordinatorProfileID, iter, 12, false, h.st)
	testutil.FailErr(t, label, err)
	h.st.turnToolPlan = turn.ToolPlan
	return turn
}

func (h *warmStandingHarness) toolContext(turn coordinatorTurnRequest) tools.ToolContext {
	tc := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: h.sess.ID, Agent: prompts.CoordinatorProfileID}}
	applyTurnStateToToolContext(context.Background(), &tc, nil, turn.SurfaceID, h.st)
	return tc
}

func (h *warmStandingHarness) assertToolDenied(t *testing.T, turn coordinatorTurnRequest, callID, name, msgID string, wantInvoked int) {
	t.Helper()
	res := h.loop.Tools.executeToolCall(context.Background(), h.sess, h.sess.ID, "run", nil, api.ToolCall{ID: callID, Name: name, Args: map[string]any{}}, h.toolContext(turn), nil, 0, msgID, api.CoordinatorRunContext{})
	if res.succeeded() || res.facts.PrimaryCode() != policycode.ToolNotOffered {
		t.Fatalf("revoked tool %q must be denied with TOOL_NOT_OFFERED, got outcome=%s code=%q", name, res.facts.Outcome, res.facts.PrimaryCode())
	}
	if h.invoked[name] != wantInvoked {
		t.Fatalf("tool %q invocation count = %d, want %d", name, h.invoked[name], wantInvoked)
	}
}

func TestStandingGrantCannotCrossProviderRebind(t *testing.T) {
	h := newWarmStandingHarness(t)
	const name = "mcp_alpha"
	first := h.buildTurn(t, 0, "initial tool offer")
	if !slices.Contains(offeredNames(first.Req.Tools), name) {
		t.Fatal("missing first binding")
	}
	base := h.toolContext(first)
	def, _ := h.reg.Definition(name)
	def.Meta.SourceID = "replacement"
	testutil.FailErr(t, "republish", h.reg.RegisterDefinition(def))
	h.loop.Context.Deps.RefreshToolContext = func(context.Context, *api.Session, inject.Machine) (tools.ToolContext, error) {
		return tools.ToolContext{Identity: base.Identity, Turn: tools.InvocationTurn{TurnOfferedToolBindings: map[string]string{name: "mcp:replacement"}}}, nil
	}
	refreshed, err := h.loop.Batch.toolContextForCall(t.Context(), h.sess, base, inject.Machine{})
	testutil.FailErr(t, "refresh", err)
	call := api.ToolCall{ID: "stale", Name: name, Args: map[string]any{}}
	res := h.loop.Tools.executeToolCall(t.Context(), h.sess, h.sess.ID, "run", nil, call, refreshed, nil, 0, "assistant", api.CoordinatorRunContext{})
	if res.facts.PrimaryCode() != policycode.ToolNotOffered || h.invoked[name] != 0 || res.receipt != nil {
		t.Fatalf("rebound tool inherited invocation: %+v", res)
	}
	next := h.buildTurn(t, 1, "reconcile replacement")
	if h.ledger.Loadable(h.sess.ID, name) || slices.Contains(offeredNames(next.Req.Tools), name) || slices.Contains(next.Req.Debug.LoadedTools, name) {
		t.Fatal("replacement inherited standing")
	}
	h.assertToolDenied(t, next, "post-reconcile", name, "assistant-2", 0)
}

func TestProviderRebindDeniesOldGrantAcrossTurnsUntilReauthorized(t *testing.T) {
	for _, tc := range []struct {
		name    string
		request bool
		worker  bool
	}{
		{name: "coordinator_predicted"},
		{name: "coordinator_requested", request: true},
		{name: "worker_requested", request: true, worker: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newWarmStandingHarness(t)
			const toolName = "mcp_alpha"
			profile := prompts.CoordinatorProfileID
			if tc.worker {
				h.sess.ParentSessionID = "parent-sess"
				profile = "worker_default"
			}
			if tc.request {
				h.ledger.Activate(h.sess.ID, []string{toolName}, "need alpha")
			}
			buildForProfile := func(iter int, label string) coordinatorTurnRequest {
				t.Helper()
				turn, err := h.loop.Model.buildTurnRequest(t.Context(), h.sess, h.sess.ID, nil, profile, iter, 12, false, h.st)
				testutil.FailErr(t, label, err)
				h.st.turnToolPlan = turn.ToolPlan
				return turn
			}

			turn1 := buildForProfile(0, "initial offer")
			if !slices.Contains(offeredNames(turn1.Req.Tools), toolName) {
				t.Fatalf("initial binding %q not offered: %v", toolName, offeredNames(turn1.Req.Tools))
			}
			okRes := h.loop.Tools.executeToolCall(t.Context(), h.sess, h.sess.ID, "run", nil, api.ToolCall{ID: "tc-alpha", Name: toolName, Args: map[string]any{}}, h.toolContext(turn1), nil, 0, "a0", api.CoordinatorRunContext{})
			if !okRes.succeeded() || h.invoked[toolName] != 1 {
				t.Fatalf("initial binding must execute: outcome=%s invoked=%d", okRes.facts.Outcome, h.invoked[toolName])
			}

			// Rebind mcp_alpha to a replacement provider in both registry and policy.
			def, _ := h.reg.Definition(toolName)
			def.Meta.SourceID = "replacement"
			testutil.FailErr(t, "republish replacement", h.reg.RegisterDefinition(def))
			h.policy.rebind(toolName, "replacement", false)

			// Same-turn stale invocation with old binding MUST be denied.
			h.assertToolDenied(t, turn1, "tc-stale", toolName, "a1", 1)

			// Same-turn reconciliation MUST withdraw the old standing grant before projection.
			reconciled := buildForProfile(1, "same-turn reconcile")
			// The replacement can be requested, but nobody has yet.
			if h.ledger.Active(h.sess.ID)[toolName] ||
				slices.Contains(offeredNames(reconciled.Req.Tools), toolName) ||
				slices.Contains(reconciled.Req.Debug.LoadedTools, toolName) {
				t.Fatalf("same-turn replacement inherited standing: offered=%v loaded=%v", offeredNames(reconciled.Req.Tools), reconciled.Req.Debug.LoadedTools)
			}
			h.assertToolDenied(t, reconciled, "tc-reconciled", toolName, "a2", 1)

			// Next warm turn exposes the replacement as loadable under the new binding identity,
			// but MUST NOT retain the old grant before explicit reauthorization.
			h.ledger.BeginTurn(h.sess.ID, turnload.TurnOpening{
				OpeningMessageID: "u3",
				Identities:       map[string]string{toolName: "mcp:replacement", "mcp_beta": "mcp:beta"},
				Loadable:         []string{"render_view", "view_image", "restore_version", "web_search", toolName, "mcp_beta"},
				Boundary:         turnload.Boundary{Cache: turnload.CacheWarm},
			}, turnload.Decision{})
			beforeReauth := buildForProfile(0, "next turn before reauthorization")
			if h.ledger.Active(h.sess.ID)[toolName] || slices.Contains(offeredNames(beforeReauth.Req.Tools), toolName) {
				t.Fatalf("replacement retained old grant across turn before reauthorization: offered=%v", offeredNames(beforeReauth.Req.Tools))
			}
			h.assertToolDenied(t, beforeReauth, "tc-before-reauth", toolName, "a3", 1)

			// Explicit reauthorization grants the replacement binding legitimately.
			h.ledger.Activate(h.sess.ID, []string{toolName}, "use replacement")
			afterReauth := buildForProfile(1, "next turn after reauthorization")
			if !slices.Contains(offeredNames(afterReauth.Req.Tools), toolName) {
				t.Fatalf("reauthorized replacement must be offered: %v", offeredNames(afterReauth.Req.Tools))
			}
			reauthCtx := h.toolContext(afterReauth)
			if got := reauthCtx.Turn.TurnOfferedToolBindings[toolName]; got != "mcp:replacement" {
				t.Fatalf("reauthorized binding = %q, want %q", got, "mcp:replacement")
			}
			reauthRes := h.loop.Tools.executeToolCall(t.Context(), h.sess, h.sess.ID, "run", nil, api.ToolCall{ID: "tc-reauth", Name: toolName, Args: map[string]any{}}, reauthCtx, nil, 0, "a4", api.CoordinatorRunContext{})
			if !reauthRes.succeeded() || h.invoked[toolName] != 2 {
				t.Fatalf("reauthorized replacement must execute: outcome=%s invoked=%d", reauthRes.facts.Outcome, h.invoked[toolName])
			}
		})
	}

	t.Run("legitimate_always_load_new_offer_uses_new_binding", func(t *testing.T) {
		h := newWarmStandingHarness(t)
		const toolName = "mcp_alpha"
		turn1 := h.buildTurn(t, 0, "initial alpha")
		def, _ := h.reg.Definition(toolName)
		def.Meta.SourceID = "replacement"
		def.Meta.AlwaysLoad = true
		def.Meta.Deferred = false
		testutil.FailErr(t, "republish always_load replacement", h.reg.RegisterDefinition(def))
		h.policy.rebind(toolName, "replacement", true)

		// Old binding is still denied even when replacement is AlwaysLoad.
		h.assertToolDenied(t, turn1, "tc-old-always", toolName, "a1", 0)

		// The new binding may load without inheriting the old grant.
		turn2 := h.buildTurn(t, 1, "legitimate always_load offer")
		if h.ledger.Active(h.sess.ID)[toolName] {
			t.Fatal("old standing grant must be withdrawn even when replacement is AlwaysLoad")
		}
		if !slices.Contains(offeredNames(turn2.Req.Tools), toolName) {
			t.Fatalf("legitimate AlwaysLoad replacement must be offered: %v", offeredNames(turn2.Req.Tools))
		}
		tctx := h.toolContext(turn2)
		if got := tctx.Turn.TurnOfferedToolBindings[toolName]; got != "mcp:replacement" {
			t.Fatalf("AlwaysLoad replacement binding = %q, want %q", got, "mcp:replacement")
		}
		res := h.loop.Tools.executeToolCall(t.Context(), h.sess, h.sess.ID, "run", nil, api.ToolCall{ID: "tc-new-always", Name: toolName, Args: map[string]any{}}, tctx, nil, 0, "a2", api.CoordinatorRunContext{})
		if !res.succeeded() || h.invoked[toolName] != 1 {
			t.Fatalf("legitimate AlwaysLoad replacement must execute: outcome=%s invoked=%d", res.facts.Outcome, h.invoked[toolName])
		}
	})
}

func TestCoordinatorWarmStandingWithdrawalAndExecutionDenial(t *testing.T) {
	ctx := context.Background()
	h := newWarmStandingHarness(t)

	turn1 := h.buildTurn(t, 0, "buildTurnRequest 1")
	raw1, err := json.Marshal(turn1.Req.Tools)
	testutil.FailErr(t, "marshal tools 1", err)
	for _, want := range []string{"command", "render_view", "view_image", "restore_version", "mcp_alpha", "mcp_beta"} {
		if !slices.Contains(offeredNames(turn1.Req.Tools), want) {
			t.Fatalf("turn1 missing standing tool %q: %v", want, offeredNames(turn1.Req.Tools))
		}
	}

	turn2 := h.buildTurn(t, 1, "buildTurnRequest 2")
	raw2, err := json.Marshal(turn2.Req.Tools)
	testutil.FailErr(t, "marshal tools 2", err)
	if string(raw1) != string(raw2) {
		t.Fatalf("standing tools changed between sends:\nbefore=%s\nafter=%s", raw1, raw2)
	}
	if slices.Contains(offeredNames(turn2.Req.Tools), "web_search") {
		t.Fatal("unrequested tool web_search must not be offered mid-turn")
	}

	h.reg.remove("mcp_alpha")
	h.policy.revoke("mcp_alpha")
	if turn3 := h.buildTurn(t, 2, "buildTurnRequest after mcp_alpha unavailable"); slices.Contains(offeredNames(turn3.Req.Tools), "mcp_alpha") {
		t.Fatalf("unavailable mcp_alpha still offered: %v", offeredNames(turn3.Req.Tools))
	}
	h.reg.remove("mcp_beta")
	h.policy.revoke("mcp_beta")
	if turn4 := h.buildTurn(t, 3, "buildTurnRequest after mcp_beta unavailable"); slices.Contains(offeredNames(turn4.Req.Tools), "mcp_beta") {
		t.Fatalf("unavailable mcp_beta still offered: %v", offeredNames(turn4.Req.Tools))
	}
	h.policy.revoke("view_image")
	turn5 := h.buildTurn(t, 4, "buildTurnRequest after view_image policy revocation")
	if slices.Contains(offeredNames(turn5.Req.Tools), "view_image") {
		t.Fatalf("policy-revoked view_image still offered: %v", offeredNames(turn5.Req.Tools))
	}
	for _, denied := range []string{"view_image", "mcp_alpha", "mcp_beta"} {
		h.assertToolDenied(t, turn5, "tc-"+denied, denied, "a1", 0)
	}

	// Explicit request_tools grant (web_search) takes effect immediately, while revoked view_image is refused.
	h.ledger.Activate(h.sess.ID, []string{"web_search", "view_image"}, "need web lookup")
	turn6 := h.buildTurn(t, 5, "buildTurnRequest after request_tools")
	if !slices.Contains(offeredNames(turn6.Req.Tools), "web_search") {
		t.Fatalf("explicitly requested web_search must be offered on next send: %v", offeredNames(turn6.Req.Tools))
	}
	if slices.Contains(offeredNames(turn6.Req.Tools), "view_image") {
		t.Fatalf("policy-revoked view_image must never be resurrected by request_tools: %v", offeredNames(turn6.Req.Tools))
	}
	okRes := h.loop.Tools.executeToolCall(ctx, h.sess, h.sess.ID, "run", nil, api.ToolCall{ID: "tc-web", Name: "web_search", Args: map[string]any{}}, h.toolContext(turn6), nil, 0, "a2", api.CoordinatorRunContext{})
	if !okRes.succeeded() || h.invoked["web_search"] != 1 {
		t.Fatalf("explicitly granted web_search must execute: outcome=%s invoked=%d", okRes.facts.Outcome, h.invoked["web_search"])
	}

	// Revoking the LAST loadable tool keeps loadable set authoritatively empty, omits from offer,
	// blocks Activate resurrection, and denies execution.
	h.policy.revoke("render_view", "restore_version", "web_search")
	turn7 := h.buildTurn(t, 6, "buildTurnRequest after revoking last loadable tool")
	h.ledger.Activate(h.sess.ID, []string{"web_search"}, "try resurrect last tool")
	turn8 := h.buildTurn(t, 7, "buildTurnRequest after resurrect attempt")
	for _, gone := range []string{"render_view", "restore_version", "web_search"} {
		if slices.Contains(offeredNames(turn7.Req.Tools), gone) || slices.Contains(offeredNames(turn8.Req.Tools), gone) {
			t.Fatalf("revoked last loadable tool %q must stay absent from offered tools", gone)
		}
	}
	h.assertToolDenied(t, turn8, "tc-last", "web_search", "a3", 1)

	// Authoritative empty offer must stay non-nil through slices.Clone and deny execution.
	h.st.stampOfferedToolNames(nil)
	emptyTctx := h.toolContext(turn8)
	if emptyTctx.Turn.TurnOfferedToolNames == nil || len(emptyTctx.Turn.TurnOfferedToolNames) != 0 {
		t.Fatalf("authoritative empty offer must be non-nil empty slice, got %#v", emptyTctx.Turn.TurnOfferedToolNames)
	}
	h.assertToolDenied(t, turn8, "tc-empty", "web_search", "a4", 1)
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

	var routes [][4]string
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Tools:  reg,
			Policy: policy,
			Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
				return settings.DefaultSessionLimits(), nil
			},
			ProjectRootCount: func(context.Context, *api.Session) (int, error) { return 1, nil },
			LoadedTools:      ledger.Active,
			BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return history, nil
			},
			ContextSurfaceDeps: ContextSurfaceDeps{
				WebSearchEnabled:       func() bool { return true },
				ReconcileStandingTools: reconcileWithLedger(ledger, reg),
				OnModelFailover: func(_ context.Context, _ *api.Session, fp, fm, tp, tm string) {
					routes = append(routes, [4]string{fp, fm, tp, tm})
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

	st := &promptLoopTurnState{}
	midTurn, err := loop.Model.buildTurnRequest(ctx, sess, sess.ID, nil, prompts.CoordinatorProfileID, 0, 8, false, st)
	testutil.FailErr(t, "mid-turn build", err)
	if slices.Contains(offeredNames(midTurn.Req.Tools), "web_search") {
		t.Fatal("deferred web_search must remain absent mid-turn")
	}
	ledger.BeginTurn(sess.ID, turnload.TurnOpening{
		OpeningMessageID: "u3",
		Loadable:         loadable,
		Boundary:         turnload.Boundary{Cache: turnload.CacheWarm},
	}, turnload.Decision{Tools: map[string]float64{"web_search": 0.9}})
	nextOpen, err := loop.Model.buildTurnRequest(ctx, sess, sess.ID, nil, prompts.CoordinatorProfileID, 0, 8, false, st)
	testutil.FailErr(t, "next turn open build", err)
	if !slices.Contains(offeredNames(nextOpen.Req.Tools), "web_search") {
		t.Fatalf("predicted web_search must appear on next turn open: %v", offeredNames(nextOpen.Req.Tools))
	}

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

	st2 := &promptLoopTurnState{}
	// completeStream sees initial route anthropic-primary/claude-sonnet-4-6 fail over to openai-backup/gpt-5.
	comp, _, err := loop.Model.completeStream(ctx, sess2, sess2.ID, nil, prompts.CoordinatorProfileID, 0, 8, false, st2, nil)
	testutil.FailErr(t, "completeStream failover", err)
	if comp.ProviderID != "openai-backup" || comp.Model != "gpt-5" {
		t.Fatalf("unexpected failover completion route: %s/%s", comp.ProviderID, comp.Model)
	}

	afterFailover, err := loop.Model.buildTurnRequest(ctx, sess2, sess2.ID, nil, prompts.CoordinatorProfileID, 1, 8, false, st2)
	testutil.FailErr(t, "buildTurnRequest after failover", err)
	if slices.Contains(offeredNames(afterFailover.Req.Tools), "web_search") {
		t.Fatalf("failover granted an unrequested tool: %v", offeredNames(afterFailover.Req.Tools))
	}
	want := [4]string{sess2.ProviderID, sess2.Model, comp.ProviderID, comp.Model}
	if len(routes) != 1 || routes[0] != want {
		t.Fatalf("route changes = %v, want %v", routes, want)
	}
}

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
		{Name: "command", Description: "Run", ArgsSchema: map[string]any{"type": "object"}},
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
			ProjectRootCount: func(context.Context, *api.Session) (int, error) { return 1, nil },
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
		Identities: map[string]string{
			mcpPermitted.Name:     "mcp:" + mcpPermitted.SourceID,
			mcpRevoked.Name:       "mcp:" + mcpRevoked.SourceID,
			mcpAlwaysRevoked.Name: "mcp:" + mcpAlwaysRevoked.SourceID,
		},
		Loadable: loadable,
		Boundary: turnload.Boundary{Cache: turnload.CacheCold, Reason: turnload.ColdFirstTurn},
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
			TurnSurfaceID:           afterTurn.SurfaceID,
			TurnToolPlan:            afterTurn.ToolPlan,
			TurnOfferedToolNames:    slices.Clone(st.offeredToolNames),
			TurnOfferedToolBindings: st.offeredToolBindings,
		},
	}
	deniedRes := loop.Tools.executeToolCall(ctx, sess, sess.ID, "run", nil, api.ToolCall{ID: "tc-revoked-mcp", Name: "mcp_github_revoked", Args: map[string]any{}}, tctx, nil, 0, "a1", api.CoordinatorRunContext{})
	if deniedRes.succeeded() || deniedRes.facts.PrimaryCode() != policycode.ToolNotOffered {
		t.Fatalf("revoked non-catalog tool must be denied with TOOL_NOT_OFFERED, got outcome=%s code=%q", deniedRes.facts.Outcome, deniedRes.facts.PrimaryCode())
	}
	if invoked["mcp_github_revoked"] != 0 {
		t.Fatalf("revoked non-catalog tool handler must never run, invoked=%d", invoked["mcp_github_revoked"])
	}

	openState := &promptLoopTurnState{}
	openTurn, err := loop.Model.buildTurnRequest(ctx, sess, sess.ID, nil, prompts.CoordinatorProfileID, 0, 8, false, openState)
	testutil.FailErr(t, "buildTurnRequest on open-world surface", err)
	if slices.Contains(offeredNames(openTurn.Req.Tools), "mcp_always_revoked") {
		t.Fatalf("revoked AlwaysLoad MCP was offered: %v", offeredNames(openTurn.Req.Tools))
	}
}
