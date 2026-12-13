package promptcache

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/assembly"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/turnreadertest"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/session/history"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/limits"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/testutil/prompttest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/promptcachesim"
)

type pc08CoordFrame struct{ ctx api.CoordinatorRunContext }

func (f pc08CoordFrame) BuildCoordinatorTurnFrame(_ context.Context, _ string, _ *api.Session) (inject.CoordinatorTurnFrame, error) {
	return inject.CoordinatorTurnFrame{RunContext: f.ctx}, nil
}

type pc08Selection struct {
	loaded map[string]bool
}

func (s pc08Selection) LoadedTools(string) map[string]bool { return s.loaded }
func (s pc08Selection) FullCatalog(string) bool            { return false }

type pc08FixedBudgets struct{ window int }

func (b pc08FixedBudgets) RequestBudget(_ context.Context, _ string, req modelcall.CompletionRequest) modelcall.RequestBudget {
	return modelcall.RequestBudget{
		Window:   b.window,
		Input:    modelcall.EstimateRequestInput(req),
		Output:   4096,
		Headroom: 1024,
	}
}

func pc08RecallToolMeta(t testing.TB) tools.ToolMeta {
	t.Helper()
	return tools.ToolMeta{
		Name:       "recall",
		ArgsSchema: promptstest.ProjectedToolSchemas(t, "recall")["recall"],
	}
}

func pc08AssemblyEngine(
	t *testing.T,
	workspacePath string,
	shuffle bool,
	loadedOrder []string,
) *assembly.AssemblyEngine {
	t.Helper()
	root := configlayout.FindModuleRoot()
	pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})

	lister := prompttest.CoordinatorTools
	if shuffle {
		lister = func(ctx context.Context, sess *api.Session, profileID string) ([]tools.ToolMeta, error) {
			metas, err := prompttest.CoordinatorTools(ctx, sess, profileID)
			if err != nil {
				return nil, err
			}
			out := slices.Clone(metas)
			slices.Reverse(out)
			return out, nil
		}
	}

	loaded := make(map[string]bool, len(loadedOrder))
	for _, name := range loadedOrder {
		loaded[name] = true
	}

	rootsLoader := func(_ context.Context, sess *api.Session) ([]map[string]any, int, string, int) {
		p := workspacePath
		if sess != nil && strings.TrimSpace(sess.WorkspacePath) != "" {
			p = sess.WorkspacePath
		}
		return []map[string]any{{
			"label":      "main",
			"path":       p,
			"is_primary": true,
			"is_active":  true,
		}}, 1, p, 0
	}

	// Standing AGENTS.md index ensures the production standing prefix exceeds
	// Claude Sonnet 4.6's 2048-token cache eligibility threshold on its own.
	standingIndex := api.Message{
		ID:      "agentsmd-index",
		Role:    api.MessageRoleSystem,
		Content: strings.Repeat("Project operating policy index for deterministic cache prefix verification. ", 160),
	}

	deps := assembly.AssemblyDeps{
		Prompts: pe,
		Injects: prompts.NewInjectRenderer(pe),
		Limits:  func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
		CoordinatorFrame: pc08CoordFrame{ctx: api.CoordinatorRunContext{
			WorkflowID:    "implement",
			CurrentPhase:  "work",
			AllowedAgents: spawn.AmbientAllowedAgents(),
		}},
		WorkspaceRoots: rootsLoader,
		Selection:      pc08Selection{loaded: loaded},
		AgentsMD: assembly.AgentsMD{
			Index: func(context.Context, *api.Session) (api.Message, bool) {
				return standingIndex, true
			},
		},
	}
	deps.TurnReader = turnreadertest.Fixture{
		Lister: lister,
		Loaded: deps.Selection.LoadedTools,
		Roots:  deps.WorkspaceRoots,
	}.TurnReader

	eng := &assembly.AssemblyEngine{}
	eng.SetDeps(deps)
	return eng
}

func pc08NewHistoryService(t *testing.T, st *store.Repositories, cfg compaction.CompactionConfig) *history.Service {
	t.Helper()
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	workspace := sessionscope.New(st.Sessions)
	svc := history.New(
		st.Sessions,
		st.Transcript,
		st.Compaction,
		lifecycle.New(st.Sessions),
		workspace,
		limits.New(settings.DefaultSessionLimits(), workspace),
		nil,
		func(context.Context, *api.Session) bool { return true },
	)
	svc.SetDataDir(t.TempDir())
	svc.SetCompactor(compaction.NewSimpleCompactor(cfg, llmtest.Summarizer{
		Structured: compaction.SummaryFormatRequested,
		Text:       "Continue from compacted context.",
	}))
	svc.Runner = nil
	return svc
}

type pc08DispatchEnv struct {
	t       *testing.T
	clk     *promptcachesim.FakeClock
	sim     *promptcachesim.Simulator
	counter promptcachesim.UnitCounter
	policy  providerprofile.PromptCachePolicy
	prof    promptcachesim.ResolvedProfile
	ap      *anthropic.Provider
	ledger  *providerwire.PromptCacheLedger
	scope   observability.PromptCacheScope
	tools   []tools.ToolMeta
	ns      promptcachesim.Namespace
}

func newPC08DispatchEnv(t *testing.T, t0 time.Time, sessionID string) *pc08DispatchEnv {
	t.Helper()
	clk := promptcachesim.NewFakeClock(t0)
	sim := promptcachesim.NewSimulator(clk)
	counter := promptcachesim.NewFixtureCounter("pc08-determinism", func(s string) int { return max(1, len(s)/4) })
	policy := providerprofile.PromptCachePolicy{
		Profile: "anthropic",
		Mode:    providerprofile.PromptCacheExplicitBreakpoints,
		Lifetime: providerprofile.PromptCacheLifetime{
			Standing: providerprofile.CacheDuration(time.Hour),
			History:  providerprofile.CacheDuration(5 * time.Minute),
		},
	}
	prof := promptcachesim.ResolveProfile(policy, promptcachesim.GrammarAnthropicMessages, "claude-sonnet-4-6")
	ap := anthropic.New("anthropic", "http://127.0.0.1:1", "fixture-key", []modelinfo.Entry{{ID: "claude-sonnet-4-6"}}).WithPromptCache(policy)
	t.Cleanup(ap.CloseIdleConnections)

	scope := providerwire.PromptCacheScope("anthropic", "claude-sonnet-4-6", modelcall.RequestDebug{
		SessionID: sessionID,
		AgentType: orchestration.ProfileCoordinator,
		Purpose:   "turn",
	})
	return &pc08DispatchEnv{
		t:       t,
		clk:     clk,
		sim:     sim,
		counter: counter,
		policy:  policy,
		prof:    prof,
		ap:      ap,
		ledger:  providerwire.NewPromptCacheLedger(),
		scope:   scope,
		tools:   []tools.ToolMeta{pc08RecallToolMeta(t)},
		ns:      promptcachesim.Namespace{RouteID: "anthropic", Model: "claude-sonnet-4-6"},
	}
}

type pc08DispatchOutcome struct {
	fitted modelcall.CompletionRequest
	wire   []byte
	simRes *promptcachesim.SimResult
	obs    observability.PromptCacheObservation
}

func (e *pc08DispatchEnv) dispatch(
	ctx context.Context,
	eng *assembly.AssemblyEngine,
	svc *history.Service,
	sess *api.Session,
	budgets history.RequestBudgets,
) pc08DispatchOutcome {
	e.t.Helper()
	loaded, err := svc.Load(ctx, sess)
	testutil.FailErr(e.t, "history.Service.Load", err)

	eng.BeginPromptTurn(sess.ID, "")
	eng.SetTurnSurfaceID(sess.ID, "implement_dispatch")
	assembled, err := eng.BuildCompletionMessages(ctx, sess, loaded, nil)
	eng.EndPromptTurn(sess.ID)
	testutil.FailErr(e.t, "AssemblyEngine.BuildCompletionMessages", err)

	thinkOff := false
	req := modelcall.CompletionRequest{
		Model:            "claude-sonnet-4-6",
		ThinkingOverride: &modelcall.ThinkingOverride{Enabled: &thinkOff},
		Tools:            e.tools,
		Debug: modelcall.RequestDebug{
			SessionID:    sess.ID,
			AgentType:    sess.AgentType,
			Purpose:      "turn",
			ProducerKind: modelcall.ProducerCoordinator,
		},
		Messages: assembled,
	}
	req.Provenance = modelcall.BuildPromptProvenance(req.Messages, req.Tools, sess.ID, sess.AgentType, "wf:1")

	fitted, err := svc.FitRequest(ctx, sess, loaded, req, budgets, nil)
	testutil.FailErr(e.t, "history.Service.FitRequest", err)

	wire, err := json.Marshal(e.ap.Prepare(fitted, false))
	testutil.FailErr(e.t, "marshal anthropic prepared wire", err)

	parsed, err := promptcachesim.ParseAnthropicRequest(wire, e.prof, e.counter, promptcachesim.ParseOptions{})
	testutil.FailErr(e.t, "parse anthropic wire", err)

	start := e.clk.Now()
	timing := promptcachesim.RequestTiming{
		Start:    start,
		Access:   start,
		Publish:  start.Add(200 * time.Millisecond),
		Complete: start.Add(500 * time.Millisecond),
	}
	simRes, err := e.sim.Simulate(promptcachesim.SimRequest{
		Namespace: e.ns,
		Profile:   e.prof,
		Counter:   e.counter,
		Parsed:    parsed,
		Timing:    timing,
	})
	testutil.FailErr(e.t, "sim.Simulate", err)

	usage := modelcall.TokenUsage{
		Present:                    true,
		PromptTokens:               simRes.Bins.TotalInput,
		CacheReadInputTokens:       simRes.Bins.Read,
		CacheCreationInputTokens:   simRes.Bins.TotalWrites(),
		CacheCreation1HInputTokens: simRes.Bins.WriteByTTL[time.Hour],
	}
	obs := e.ledger.Observe(e.scope, fitted, e.policy, usage, timing.Start, timing.Complete, false)
	return pc08DispatchOutcome{
		fitted: fitted,
		wire:   wire,
		simRes: simRes,
		obs:    obs,
	}
}

func pc08HasReceiptKind(receipts []modelcall.PromptChangeReceipt, kind modelcall.PromptChangeReceiptKind) bool {
	for _, r := range receipts {
		if r.Kind == kind {
			return true
		}
	}
	return false
}

func pc08AppendToolExchangeErr(ctx context.Context, st *store.Repositories, sessionID string, seq int, body string) error {
	callID := fmt.Sprintf("call-%04d", seq)
	asstID := fmt.Sprintf("asst-%04d", seq)
	toolID := fmt.Sprintf("tool-%04d", seq)
	return st.Transcript.AppendMessages(ctx, sessionID,
		api.Message{
			ID:        asstID,
			Role:      api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{{ID: callID, Name: "read"}},
		},
		api.Message{
			ID:      toolID,
			Role:    api.MessageRoleTool,
			Content: body,
			ToolResult: &api.ToolResult{
				Tool:               "read",
				ToolCallID:         callID,
				AssistantMessageID: asstID,
				Content:            body,
				Outcome:            api.ToolResultOutcomeCompleted,
			},
		},
	)
}

func pc08AppendToolExchange(t *testing.T, st *store.Repositories, sessionID string, seq int, body string) {
	t.Helper()
	testutil.FailErr(t, fmt.Sprintf("append tool exchange %d", seq), pc08AppendToolExchangeErr(t.Context(), st, sessionID, seq, body))
}

func pc08AssertLineageValid(t *testing.T, rows []api.Message) {
	t.Helper()
	var prevOrd int64
	callSeen := map[string]bool{}
	for _, m := range rows {
		if m.Ord > 0 {
			if m.Ord < prevOrd {
				t.Fatalf("non-monotonic canonical ordinal: %d after %d (id=%s)", m.Ord, prevOrd, m.ID)
			}
			prevOrd = m.Ord
		}
		for _, tc := range m.ToolCalls {
			callSeen[tc.ID] = true
		}
		if m.Role == api.MessageRoleTool && m.ToolResult != nil && m.ToolResult.ToolCallID != "" {
			if !callSeen[m.ToolResult.ToolCallID] {
				t.Fatalf("orphaned tool result %s for missing call %s", m.ID, m.ToolResult.ToolCallID)
			}
		}
	}
}

// TestPC08ProductionAssemblyDeterminismAndDateCrossing drives actual production
// standing + history assembly under shuffled inputs, fresh renderer construction,
// equal held marks, same-day clock changes, and a configured date crossing.
func TestPC08ProductionAssemblyDeterminismAndDateCrossing(t *testing.T) {
	ctx := t.Context()
	workspaceDir := t.TempDir()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{
		Posture: api.SessionPostureBuild,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	sess.AgentType = orchestration.ProfileCoordinator
	sess.WorkspacePath = workspaceDir

	err = st.Transcript.AppendMessages(ctx, sess.ID, api.Message{
		ID:      "opener",
		Role:    api.MessageRoleUser,
		Content: "Inspect the repository and verify prompt cache determinism.",
	})
	testutil.FailErr(t, "seed opener", err)
	for i := 1; i <= 6; i++ {
		pc08AppendToolExchange(t, st, sess.ID, i, fmt.Sprintf("tool output %02d for determinism check", i))
	}

	cfg := compaction.DefaultCompactionConfig()

	// Warm prompt catalog and utility renderer outside synctest so cross-process
	// catalog locks do not interact with the fake bubble clock.
	engWarm := pc08AssemblyEngine(t, workspaceDir, false, []string{"read", "grep", "edit"})
	loadedOutside, err := pc08NewHistoryService(t, st, cfg).Load(ctx, sess)
	testutil.FailErr(t, "warm load", err)
	engWarm.BeginPromptTurn(sess.ID, "")
	engWarm.SetTurnSurfaceID(sess.ID, "implement_dispatch")
	_, err = engWarm.BuildCompletionMessages(ctx, sess, loadedOutside, nil)
	engWarm.EndPromptTurn(sess.ID)
	testutil.FailErr(t, "warm assembly", err)
	_, err = guidance.RenderTodayLine(ctx, time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC), "2025-10")
	testutil.FailErr(t, "warm RenderTodayLine", err)

	t.Run("shuffled inputs fresh renderers and equal held marks produce byte-identical wire", func(t *testing.T) {
		t0 := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
		tightCfg := compaction.DefaultCompactionConfig()
		tightCfg.ModelContextWindow = 65536
		tightCfg.HardCeilingTokens = 20000
		tightCfg.TargetTokens = 10000
		tightBudgets := pc08FixedBudgets{window: tightCfg.ModelContextWindow}

		// Seed enough large tool exchanges so both services establish equal
		// non-zero held fit/body marks before comparing wire bytes.
		stHeld := storetest.New(t, testdbseed.DefaultProjectID)
		sessHeld, herr := stHeld.Sessions.Create(ctx, api.CreateSessionRequest{
			Posture: api.SessionPostureBuild,
		}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create held session", herr)
		sessHeld.AgentType = orchestration.ProfileCoordinator
		sessHeld.WorkspacePath = workspaceDir
		herr = stHeld.Transcript.AppendMessages(ctx, sessHeld.ID, api.Message{
			ID:      "opener",
			Role:    api.MessageRoleUser,
			Content: "Establish non-zero held marks across two independent renderers.",
		})
		testutil.FailErr(t, "seed held opener", herr)
		largeBody := strings.Repeat("held-mark determinism payload for comparison. ", 420)
		for i := 1; i <= 20; i++ {
			pc08AppendToolExchange(t, stHeld, sessHeld.ID, i, largeBody)
		}

		engA := pc08AssemblyEngine(t, workspaceDir, false, []string{"read", "grep", "edit", "pack_board"})
		svcA := pc08NewHistoryService(t, stHeld, tightCfg)
		envA := newPC08DispatchEnv(t, t0, sessHeld.ID)
		outA1 := envA.dispatch(ctx, engA, svcA, sessHeld, tightBudgets)
		testutil.FailErr(t, "validate obsA1", providerwire.ValidateBreakLedger(outA1.obs))

		// Fresh renderer, fresh AssemblyEngine, fresh Service with shuffled inputs.
		engB := pc08AssemblyEngine(t, workspaceDir, true, []string{"pack_board", "edit", "grep", "read"})
		svcB := pc08NewHistoryService(t, stHeld, tightCfg)
		envB := newPC08DispatchEnv(t, t0, sessHeld.ID)
		outB1 := envB.dispatch(ctx, engB, svcB, sessHeld, tightBudgets)
		testutil.FailErr(t, "validate obsB1", providerwire.ValidateBreakLedger(outB1.obs))

		if outA1.fitted.Debug.HistoryCut.FitOrd != outB1.fitted.Debug.HistoryCut.FitOrd ||
			outA1.fitted.Debug.HistoryCut.BodiesOrd != outB1.fitted.Debug.HistoryCut.BodiesOrd {
			t.Fatalf("equal inputs produced different held marks: %+v vs %+v",
				outA1.fitted.Debug.HistoryCut, outB1.fitted.Debug.HistoryCut)
		}
		if !bytes.Equal(outA1.wire, outB1.wire) {
			t.Fatalf("wire payloads differed under shuffled inputs and fresh renderer construction (len %d vs %d)", len(outA1.wire), len(outB1.wire))
		}

		// Second dispatch with equal held marks already populated on both services.
		pc08AppendToolExchange(t, stHeld, sessHeld.ID, 21, "post-held-mark comparison exchange")
		envA.clk.Advance(15 * time.Second)
		envB.clk.Advance(15 * time.Second)
		outA2 := envA.dispatch(ctx, engA, svcA, sessHeld, tightBudgets)
		outB2 := envB.dispatch(ctx, engB, svcB, sessHeld, tightBudgets)
		testutil.FailErr(t, "validate obsA2", providerwire.ValidateBreakLedger(outA2.obs))
		testutil.FailErr(t, "validate obsB2", providerwire.ValidateBreakLedger(outB2.obs))
		if !bytes.Equal(outA2.wire, outB2.wire) {
			t.Fatalf("wire payloads with equal held marks differed (len %d vs %d)", len(outA2.wire), len(outB2.wire))
		}
	})

	t.Run("same-day clocks and configured date crossing emit dated receipt iff standing bytes change", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			bctx := t.Context()
			eng := pc08AssemblyEngine(t, workspaceDir, false, []string{"read", "grep", "edit"})
			policy := providerprofile.Anthropic().PromptCache
			ap := anthropic.New("anthropic", "http://127.0.0.1:1", "fixture-key", []modelinfo.Entry{{ID: "claude-sonnet-4-6"}}).WithPromptCache(policy)
			t.Cleanup(ap.CloseIdleConnections)
			ledger := providerwire.NewPromptCacheLedger()
			scope := providerwire.PromptCacheScope("anthropic", "claude-sonnet-4-6", modelcall.RequestDebug{
				SessionID: sess.ID, AgentType: orchestration.ProfileCoordinator, Purpose: "turn",
			})

			assembleAtNow := func() (modelcall.CompletionRequest, []byte) {
				eng.BeginPromptTurn(sess.ID, "")
				eng.SetTurnSurfaceID(sess.ID, "implement_dispatch")
				msgs, berr := eng.BuildCompletionMessages(bctx, sess, loadedOutside, nil)
				eng.EndPromptTurn(sess.ID)
				testutil.FailErr(t, "BuildCompletionMessages", berr)
				thinkOff := false
				req := modelcall.CompletionRequest{
					Model:            "claude-sonnet-4-6",
					ThinkingOverride: &modelcall.ThinkingOverride{Enabled: &thinkOff},
					Messages:         msgs,
					Debug: modelcall.RequestDebug{
						SessionID:    sess.ID,
						AgentType:    sess.AgentType,
						Purpose:      "turn",
						ProducerKind: modelcall.ProducerCoordinator,
					},
				}
				req.Provenance = modelcall.BuildPromptProvenance(req.Messages, nil, sess.ID, sess.AgentType, "wf:1")
				raw, merr := json.Marshal(ap.Prepare(req, false))
				testutil.FailErr(t, "marshal wire", merr)
				return req, raw
			}

			// Same-day clocks kept inside the 1h standing TTL around UTC midnight:
			// 23:30 UTC -> 23:50 UTC (same day) -> 00:10 UTC (next day).
			time.Sleep(23*time.Hour + 30*time.Minute)
			t1 := time.Now()
			req1, wire1 := assembleAtNow()
			today1, err := guidance.RenderTodayLine(bctx, t1, "2025-10")
			testutil.FailErr(t, "RenderTodayLine t1", err)
			obs1 := ledger.Observe(scope, req1, policy, modelcall.TokenUsage{
				Present: true, PromptTokens: 3000, CacheCreationInputTokens: 3000, CacheCreation1HInputTokens: 2400,
			}, t1, t1.Add(time.Second), false)
			testutil.FailErr(t, "validate obs1", providerwire.ValidateBreakLedger(obs1))

			time.Sleep(20 * time.Minute)
			t2 := time.Now()
			req2, wire2 := assembleAtNow()
			today2, err := guidance.RenderTodayLine(bctx, t2, "2025-10")
			testutil.FailErr(t, "RenderTodayLine t2", err)

			if !bytes.Equal(wire1, wire2) {
				t.Fatal("same-day clock change altered coordinator standing/history wire bytes")
			}
			if today1 != today2 {
				t.Fatalf("same-day clock change altered RenderTodayLine: %q vs %q", today1, today2)
			}
			if pc08HasReceiptKind(req2.Provenance.Receipts, modelcall.ReceiptStandingDecision) {
				t.Fatal("same-day render must not emit a dated-standing receipt")
			}
			obs2 := ledger.Observe(scope, req2, policy, modelcall.TokenUsage{
				Present: true, PromptTokens: 3000, CacheReadInputTokens: 3000,
			}, t2, t2.Add(time.Second), false)
			testutil.FailErr(t, "validate obs2", providerwire.ValidateBreakLedger(obs2))
			if obs2.StandingChanged || obs2.UnattributedEdits != 0 {
				t.Fatalf("same-day observation reported standing change or unattributed edit: %+v", obs2)
			}

			// Configured date crossing: advance past UTC midnight into day 2 (00:10 UTC).
			time.Sleep(20 * time.Minute)
			tNext := time.Now()
			if tNext.UTC().Format("2006-01-02") == t1.UTC().Format("2006-01-02") {
				t.Fatalf("clock did not cross date boundary: %s -> %s", t1, tNext)
			}
			reqNext, wireNext := assembleAtNow()
			if !bytes.Equal(wire1, wireNext) {
				t.Fatal("stock coordinator standing does not render a date and must remain byte-identical across date crossing")
			}
			if pc08HasReceiptKind(reqNext.Provenance.Receipts, modelcall.ReceiptStandingDecision) {
				t.Fatal("unchanged stock coordinator standing across date crossing must not emit a dated-standing receipt")
			}
			obsNext := ledger.Observe(scope, reqNext, policy, modelcall.TokenUsage{
				Present: true, PromptTokens: 3000, CacheReadInputTokens: 3000,
			}, tNext, tNext.Add(time.Second), false)
			testutil.FailErr(t, "validate obsNext", providerwire.ValidateBreakLedger(obsNext))
			if obsNext.StandingChanged || obsNext.UnattributedEdits != 0 {
				t.Fatalf("unchanged coordinator standing across date crossing reported drift: %+v", obsNext)
			}

			// Production dated-standing renderer (guidance.RenderTodayLine): date crossing
			// genuinely changes rendered bytes, so the break ledger requires a scoped
			// standing receipt iff the rendered standing actually changed.
			todayNext, err := guidance.RenderTodayLine(bctx, tNext, "2025-10")
			testutil.FailErr(t, "RenderTodayLine next day", err)
			if todayNext == today1 {
				t.Fatalf("RenderTodayLine did not change across date crossing: %q", todayNext)
			}

			datedLedger := providerwire.NewPromptCacheLedger()
			datedScope := providerwire.PromptCacheScope("anthropic", "claude-sonnet-4-6", modelcall.RequestDebug{
				SessionID: sess.ID + "-dated", AgentType: "summarizer", Purpose: "summary",
			})
			mkDatedReq := func(today string, withReceipt bool) modelcall.CompletionRequest {
				msgs := []api.Message{
					{Role: api.MessageRoleSystem, Content: today + "\n\nStatic summary instructions.", PromptCacheBreakpoint: api.PromptCacheTierStanding},
					{ID: "u1", Ord: 1, Role: api.MessageRoleUser, Content: "Summarize session.", PromptCacheBreakpoint: api.PromptCacheTierHistory},
				}
				r := modelcall.CompletionRequest{Model: "claude-sonnet-4-6", Messages: msgs}
				r.Provenance = modelcall.BuildPromptProvenance(msgs, nil, sess.ID+"-dated", "summarizer", "v1")
				if withReceipt {
					r.Provenance.AddReceipts(modelcall.PromptChangeReceipt{
						Kind:     modelcall.ReceiptStandingDecision,
						Tier:     modelcall.PromptSourceTierStanding,
						SourceID: "standing:system_prompt",
						Reason:   "dated_standing_rollover",
						Revision: tNext.UTC().Format("2006-01-02"),
					})
				}
				return r
			}

			obsD1 := datedLedger.Observe(datedScope, mkDatedReq(today1, false), policy, modelcall.TokenUsage{
				Present: true, PromptTokens: 400, CacheCreationInputTokens: 400,
			}, t1, t1.Add(time.Second), false)
			testutil.FailErr(t, "validate dated day 1", providerwire.ValidateBreakLedger(obsD1))

			obsD1Same := datedLedger.Observe(datedScope, mkDatedReq(today2, false), policy, modelcall.TokenUsage{
				Present: true, PromptTokens: 400, CacheReadInputTokens: 400,
			}, t2, t2.Add(time.Second), false)
			testutil.FailErr(t, "validate dated same-day without receipt", providerwire.ValidateBreakLedger(obsD1Same))

			// Next-day observation WITHOUT receipt must fail ValidateBreakLedger.
			unattributedLedger := providerwire.NewPromptCacheLedger()
			_ = unattributedLedger.Observe(datedScope, mkDatedReq(today1, false), policy, modelcall.TokenUsage{
				Present: true, PromptTokens: 400, CacheCreationInputTokens: 400,
			}, t1, t1.Add(time.Second), false)
			obsUnattr := unattributedLedger.Observe(datedScope, mkDatedReq(todayNext, false), policy, modelcall.TokenUsage{
				Present: true, PromptTokens: 400, CacheCreationInputTokens: 400,
			}, tNext, tNext.Add(time.Second), false)
			if err := providerwire.ValidateBreakLedger(obsUnattr); err == nil {
				t.Fatal("dated standing change across midnight without receipt must fail ValidateBreakLedger")
			}

			// Next-day observation WITH scoped dated-standing receipt passes.
			obsD2 := datedLedger.Observe(datedScope, mkDatedReq(todayNext, true), policy, modelcall.TokenUsage{
				Present: true, PromptTokens: 400, CacheCreationInputTokens: 400,
			}, tNext, tNext.Add(time.Second), false)
			testutil.FailErr(t, "validate dated day 2 with receipt", providerwire.ValidateBreakLedger(obsD2))
			if !obsD2.StandingChanged || obsD2.UnattributedEdits != 0 {
				t.Fatalf("dated day 2 expected attributed standing change, got %+v", obsD2)
			}
		})
	})
}
