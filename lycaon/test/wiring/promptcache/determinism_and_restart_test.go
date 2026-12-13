package promptcache

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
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
	anchortestsetup "github.com/lycaon/lycaon/internal/testsetup/anchor"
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

var pc08InstallAnchorOnce sync.Once

func pc08AssemblyEngine(
	t *testing.T,
	workspacePath string,
	shuffle bool,
	loadedOrder []string,
) *assembly.AssemblyEngine {
	t.Helper()
	pc08InstallAnchorOnce.Do(anchortestsetup.Install)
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

// pc08FallbackCompaction hides store.HistorySnapshotReader so tests can
// exercise the non-snapshot fallback projection path over the same SQLite store.
type pc08FallbackCompaction struct {
	history.Compaction
}

func pc08NewHistoryService(t *testing.T, st *store.Repositories, cfg compaction.CompactionConfig) *history.Service {
	t.Helper()
	return pc08NewHistoryServiceWithMode(t, st, cfg, true)
}

func pc08NewHistoryServiceWithMode(
	t *testing.T,
	st *store.Repositories,
	cfg compaction.CompactionConfig,
	useSnapshot bool,
) *history.Service {
	t.Helper()
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	workspace := sessionscope.New(st.Sessions)
	var compStore history.Compaction = st.Compaction
	if !useSnapshot {
		compStore = pc08FallbackCompaction{Compaction: st.Compaction}
	}
	svc := history.New(
		st.Sessions,
		st.Transcript,
		compStore,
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

type pc08LoopbackRecord struct {
	wire   []byte
	parsed *promptcachesim.ParsedRequest
	simRes *promptcachesim.SimResult
	timing promptcachesim.RequestTiming
}

type pc08DispatchEnv struct {
	t       *testing.T
	clk     *promptcachesim.FakeClock
	sim     *promptcachesim.Simulator
	counter promptcachesim.UnitCounter
	policy  providerprofile.PromptCachePolicy
	prof    promptcachesim.ResolvedProfile
	srv     *httptest.Server
	ap      *anthropic.Provider
	ledger  *providerwire.PromptCacheLedger
	scope   observability.PromptCacheScope
	tools   []tools.ToolMeta
	ns      promptcachesim.Namespace

	mu        sync.Mutex
	parseOpts promptcachesim.ParseOptions
	seq       int
	last      pc08LoopbackRecord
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
	ns := promptcachesim.Namespace{RouteID: "anthropic", Model: "claude-sonnet-4-6"}

	env := &pc08DispatchEnv{
		t:       t,
		clk:     clk,
		sim:     sim,
		counter: counter,
		policy:  policy,
		prof:    prof,
		ledger:  providerwire.NewPromptCacheLedger(),
		scope: providerwire.PromptCacheScope("anthropic", "claude-sonnet-4-6", modelcall.RequestDebug{
			SessionID: sessionID,
			AgentType: orchestration.ProfileCoordinator,
			Purpose:   "turn",
		}),
		tools: []tools.ToolMeta{pc08RecallToolMeta(t)},
		ns:    ns,
	}

	env.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/messages" {
			http.Error(w, fmt.Sprintf("unexpected route %s %s", r.Method, r.URL.Path), http.StatusNotFound)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read body: "+err.Error(), http.StatusBadRequest)
			return
		}
		env.mu.Lock()
		opts := env.parseOpts
		env.seq++
		seq := env.seq
		env.mu.Unlock()

		parsed, err := promptcachesim.ParseAnthropicRequest(body, env.prof, env.counter, opts)
		if err != nil {
			http.Error(w, "parse anthropic: "+err.Error(), http.StatusBadRequest)
			return
		}
		start := env.clk.Now()
		timing := promptcachesim.RequestTiming{
			Start:    start,
			Access:   start,
			Publish:  start.Add(200 * time.Millisecond),
			Complete: start.Add(500 * time.Millisecond),
		}
		simRes, err := env.sim.Simulate(promptcachesim.SimRequest{
			Namespace: env.ns,
			Profile:   env.prof,
			Counter:   env.counter,
			Parsed:    parsed,
			Timing:    timing,
		})
		if err != nil {
			http.Error(w, "simulate: "+err.Error(), http.StatusBadRequest)
			return
		}

		env.mu.Lock()
		env.last = pc08LoopbackRecord{
			wire:   bytes.Clone(body),
			parsed: parsed,
			simRes: simRes,
			timing: timing,
		}
		env.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          fmt.Sprintf("msg_%d", seq),
			"type":        "message",
			"role":        "assistant",
			"content":     []map[string]any{{"type": "text", "text": "ok"}},
			"stop_reason": "end_turn",
			"usage": map[string]any{
				"input_tokens":                simRes.Bins.Uncached,
				"output_tokens":               16,
				"cache_read_input_tokens":     simRes.Bins.Read,
				"cache_creation_input_tokens": simRes.Bins.TotalWrites(),
				"cache_creation": map[string]any{
					"ephemeral_1h_input_tokens": simRes.Bins.WriteByTTL[time.Hour],
					"ephemeral_5m_input_tokens": simRes.Bins.WriteByTTL[5*time.Minute],
				},
			},
		})
	}))
	t.Cleanup(env.srv.Close)

	env.ap = anthropic.New("anthropic", env.srv.URL, "fixture-key", []modelinfo.Entry{{ID: "claude-sonnet-4-6"}}).WithPromptCache(policy)
	t.Cleanup(env.ap.CloseIdleConnections)
	return env
}

type pc08DispatchOutcome struct {
	fitted modelcall.CompletionRequest
	wire   []byte
	parsed *promptcachesim.ParsedRequest
	simRes *promptcachesim.SimResult
	obs    observability.PromptCacheObservation
}

func pc08HasVolatileTail(msgs []api.Message) bool {
	histIdx := -1
	for i, m := range msgs {
		if m.PromptCacheBreakpoint == api.PromptCacheTierHistory {
			histIdx = i
		}
	}
	return histIdx >= 0 && histIdx < len(msgs)-1
}

func pc08AssertCapturedAttemptAndLineage(
	t *testing.T,
	capture *modelcall.RequestControlCapture,
	httpWire []byte,
	parsed *promptcachesim.ParsedRequest,
	hasVolatileTail bool,
) []byte {
	t.Helper()
	if capture == nil || capture.Wire == nil {
		t.Fatal("dispatch missing RequestControlCapture / WireCapture")
	}
	wireBody, _, wireCount := capture.Wire.Snapshot()
	if wireCount != 1 || len(wireBody) == 0 {
		t.Fatalf("expected 1 serialized wire capture with non-empty body, got count=%d len=%d", wireCount, len(wireBody))
	}
	if !bytes.Equal(wireBody, httpWire) {
		t.Fatalf("captured wire bytes (len %d) did not match HTTP body sent to loopback (len %d)", len(wireBody), len(httpWire))
	}
	if got := capture.PhysicalAttemptCount(); got != 1 {
		t.Fatalf("expected 1 physical attempt on ControlCapture, got %d", got)
	}
	if len(capture.ModelInput()) == 0 {
		t.Fatal("ControlCapture.ModelInput() was empty after Complete")
	}
	prov := capture.Provenance()
	if prov == nil || len(prov.Sources) == 0 || len(prov.WireBlocks) == 0 {
		t.Fatalf("ControlCapture.Provenance() missing mapped wire blocks: %+v", prov)
	}
	for i, wb := range prov.WireBlocks {
		if len(wb.Sources) == 0 {
			t.Fatalf("wire block %d (%s) has empty mapped source lineage", i, wb.Section)
		}
	}
	if hasVolatileTail && len(parsed.Violations) > 0 {
		t.Fatalf("volatile-tail wire legality violated: %+v", parsed.Violations)
	}
	return wireBody
}

func (e *pc08DispatchEnv) dispatchRequest(
	ctx context.Context,
	req modelcall.CompletionRequest,
) pc08DispatchOutcome {
	e.t.Helper()
	hasVolatileTail := pc08HasVolatileTail(req.Messages)
	e.mu.Lock()
	e.parseOpts = promptcachesim.ParseOptions{HasVolatileTail: hasVolatileTail}
	e.mu.Unlock()

	capture := &modelcall.RequestControlCapture{Wire: &modelcall.WireCapture{}}
	req.ControlCapture = capture

	comp, err := e.ap.Complete(ctx, req)
	testutil.FailErr(e.t, "anthropic.Provider.Complete", err)

	e.mu.Lock()
	rec := e.last
	e.mu.Unlock()

	wireBody := pc08AssertCapturedAttemptAndLineage(e.t, capture, rec.wire, rec.parsed, hasVolatileTail)
	testutil.FailErr(e.t, "simulator billing conservation", rec.simRes.Bins.VerifyConservation())

	obs := e.ledger.Observe(e.scope, req, e.policy, comp.Usage, rec.timing.Start, rec.timing.Complete, false)
	return pc08DispatchOutcome{
		fitted: req,
		wire:   wireBody,
		parsed: rec.parsed,
		simRes: rec.simRes,
		obs:    obs,
	}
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

	return e.dispatchRequest(ctx, fitted)
}

func pc08StandingCheckpointTokens(parsed *promptcachesim.ParsedRequest) int {
	cum := 0
	for i, pos := range parsed.Positions {
		cum += pos.Tokens
		if pos.Marker != nil && pos.Marker.TTL == time.Hour {
			return cum
		}
		for _, m := range parsed.Markers {
			if m.PositionIndex == i && m.TTL == time.Hour {
				return cum
			}
		}
	}
	return 0
}

func pc08EligibleCheckpointTokens(res *promptcachesim.SimResult) int {
	return res.Bins.Read + res.Bins.TotalWrites()
}

func pc08AssertRewrittenIntervals(
	t *testing.T,
	label string,
	res *promptcachesim.SimResult,
	minReadTokens int,
	wantWriteTTL time.Duration,
) (writtenStart, writtenEnd, writtenTokens int) {
	t.Helper()
	testutil.FailErr(t, label+" billing conservation", res.Bins.VerifyConservation())
	if res.Bins.Read < minReadTokens {
		t.Fatalf("%s: read=%d < minReadTokens=%d (bins=%+v)", label, res.Bins.Read, minReadTokens, res.Bins)
	}
	readEnd := 0
	writtenStart = -1
	for _, iv := range res.Intervals {
		switch iv.Bin {
		case "read":
			if iv.PrimaryCause != promptcachesim.CauseCacheHit {
				t.Fatalf("%s: read interval [%d,%d) had cause %q, want cache_hit", label, iv.StartTokens, iv.EndTokens, iv.PrimaryCause)
			}
			if iv.EndTokens > readEnd {
				readEnd = iv.EndTokens
			}
		case "write":
			if iv.StartTokens < res.Bins.Read {
				t.Fatalf("%s: write interval [%d,%d) overlapped reused prefix read=%d", label, iv.StartTokens, iv.EndTokens, res.Bins.Read)
			}
			if wantWriteTTL > 0 && iv.TTL != wantWriteTTL {
				t.Fatalf("%s: write interval [%d,%d) charged TTL=%s, want %s", label, iv.StartTokens, iv.EndTokens, iv.TTL, wantWriteTTL)
			}
			if writtenStart < 0 || iv.StartTokens < writtenStart {
				writtenStart = iv.StartTokens
			}
			if iv.EndTokens > writtenEnd {
				writtenEnd = iv.EndTokens
			}
			writtenTokens += iv.EndTokens - iv.StartTokens
		}
	}
	if readEnd != res.Bins.Read {
		t.Fatalf("%s: read interval end=%d != Bins.Read=%d", label, readEnd, res.Bins.Read)
	}
	if writtenTokens != res.Bins.TotalWrites() {
		t.Fatalf("%s: write interval tokens=%d != Bins.TotalWrites()=%d", label, writtenTokens, res.Bins.TotalWrites())
	}
	if wantWriteTTL > 0 {
		if res.Bins.WriteByTTL[wantWriteTTL] != res.Bins.TotalWrites() {
			t.Fatalf("%s: expected all writes (%d) charged to TTL %s, got %+v", label, res.Bins.TotalWrites(), wantWriteTTL, res.Bins.WriteByTTL)
		}
		for ttl, n := range res.Bins.WriteByTTL {
			if ttl != wantWriteTTL && n != 0 {
				t.Fatalf("%s: unexpected write=%d charged to TTL %s (want only %s)", label, n, ttl, wantWriteTTL)
			}
		}
	}
	return writtenStart, writtenEnd, writtenTokens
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
		var (
			t1, t2, tNext          time.Time
			req1, req2, reqNext    modelcall.CompletionRequest
			today1, today2, todayN string
		)
		// Assemble under a real fake wall clock inside synctest (no sockets inside bubble).
		synctest.Test(t, func(t *testing.T) {
			bctx := t.Context()
			eng := pc08AssemblyEngine(t, workspaceDir, false, []string{"read", "grep", "edit"})
			assembleAtNow := func() modelcall.CompletionRequest {
				eng.BeginPromptTurn(sess.ID, "")
				eng.SetTurnSurfaceID(sess.ID, "implement_dispatch")
				msgs, berr := eng.BuildCompletionMessages(bctx, sess, loadedOutside, nil)
				eng.EndPromptTurn(sess.ID)
				testutil.FailErr(t, "BuildCompletionMessages", berr)
				thinkOff := false
				r := modelcall.CompletionRequest{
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
				r.Provenance = modelcall.BuildPromptProvenance(r.Messages, nil, sess.ID, sess.AgentType, "wf:1")
				return r
			}

			// 23:55 UTC -> 23:58 UTC (same day, within 5m history TTL) -> 00:01 UTC (date crossing).
			time.Sleep(23*time.Hour + 55*time.Minute)
			t1 = time.Now().UTC()
			req1 = assembleAtNow()
			var rerr error
			today1, rerr = guidance.RenderTodayLine(bctx, t1, "2025-10")
			testutil.FailErr(t, "RenderTodayLine t1", rerr)

			time.Sleep(3 * time.Minute)
			t2 = time.Now().UTC()
			req2 = assembleAtNow()
			today2, rerr = guidance.RenderTodayLine(bctx, t2, "2025-10")
			testutil.FailErr(t, "RenderTodayLine t2", rerr)

			time.Sleep(3 * time.Minute)
			tNext = time.Now().UTC()
			if tNext.Format("2006-01-02") == t1.Format("2006-01-02") {
				t.Fatalf("clock did not cross date boundary: %s -> %s", t1, tNext)
			}
			reqNext = assembleAtNow()
			todayN, rerr = guidance.RenderTodayLine(bctx, tNext, "2025-10")
			testutil.FailErr(t, "RenderTodayLine next day", rerr)
		})

		// Dispatch through real anthropic.Provider.Complete + strict loopback + ControlCapture.
		coordEnv := newPC08DispatchEnv(t, t1, sess.ID)
		out1 := coordEnv.dispatchRequest(ctx, req1)
		testutil.FailErr(t, "validate obs1", providerwire.ValidateBreakLedger(out1.obs))

		coordEnv.clk.Advance(t2.Sub(t1))
		out2 := coordEnv.dispatchRequest(ctx, req2)
		if !bytes.Equal(out1.wire, out2.wire) {
			t.Fatal("same-day clock change altered coordinator standing/history wire bytes")
		}
		if today1 != today2 {
			t.Fatalf("same-day clock change altered RenderTodayLine: %q vs %q", today1, today2)
		}
		if pc08HasReceiptKind(req2.Provenance.Receipts, modelcall.ReceiptStandingDecision) {
			t.Fatal("same-day render must not emit a dated-standing receipt")
		}
		testutil.FailErr(t, "validate obs2", providerwire.ValidateBreakLedger(out2.obs))
		if out2.obs.StandingChanged || out2.obs.UnattributedEdits != 0 {
			t.Fatalf("same-day observation reported standing change or unattributed edit: %+v", out2.obs)
		}

		coordEnv.clk.Advance(tNext.Sub(t2))
		outNext := coordEnv.dispatchRequest(ctx, reqNext)
		if !bytes.Equal(out1.wire, outNext.wire) {
			t.Fatal("stock coordinator standing does not render a date and must remain byte-identical across date crossing")
		}
		if pc08HasReceiptKind(reqNext.Provenance.Receipts, modelcall.ReceiptStandingDecision) {
			t.Fatal("unchanged stock coordinator standing across date crossing must not emit a dated-standing receipt")
		}
		testutil.FailErr(t, "validate obsNext", providerwire.ValidateBreakLedger(outNext.obs))
		if outNext.obs.StandingChanged || outNext.obs.UnattributedEdits != 0 {
			t.Fatalf("unchanged coordinator standing across date crossing reported drift: %+v", outNext.obs)
		}

		// Production dated-standing renderer (guidance.RenderTodayLine): date crossing
		// genuinely changes rendered bytes, so the break ledger requires a scoped
		// standing receipt iff the rendered standing actually changed.
		if todayN == today1 {
			t.Fatalf("RenderTodayLine did not change across date crossing: %q", todayN)
		}
		standingPad := strings.Repeat("Static summary standing policy for dated rollover verification. ", 180)
		mkDatedReq := func(today string, dateRev string, withReceipt bool) modelcall.CompletionRequest {
			thinkOff := false
			msgs := []api.Message{
				{Role: api.MessageRoleSystem, Content: today + "\n\n" + standingPad, PromptCacheBreakpoint: api.PromptCacheTierStanding},
				{ID: "u1", Ord: 1, Role: api.MessageRoleUser, Content: "Summarize session.", PromptCacheBreakpoint: api.PromptCacheTierHistory},
			}
			r := modelcall.CompletionRequest{
				Model:            "claude-sonnet-4-6",
				ThinkingOverride: &modelcall.ThinkingOverride{Enabled: &thinkOff},
				Messages:         msgs,
				Debug: modelcall.RequestDebug{
					SessionID:    sess.ID + "-dated",
					AgentType:    "summarizer",
					Purpose:      "summary",
					ProducerKind: modelcall.ProducerCoordinator,
				},
			}
			r.Provenance = modelcall.BuildPromptProvenance(msgs, nil, sess.ID+"-dated", "summarizer", dateRev)
			if withReceipt {
				r.Provenance.AddReceipts(modelcall.PromptChangeReceipt{
					Kind:     modelcall.ReceiptStandingDecision,
					Tier:     modelcall.PromptSourceTierStanding,
					SourceID: "standing:system_prompt",
					Reason:   "dated_standing_rollover",
					Revision: dateRev,
				})
			}
			return r
		}

		day1Rev := t1.UTC().Format("2006-01-02")
		day2Rev := tNext.UTC().Format("2006-01-02")

		datedEnv := newPC08DispatchEnv(t, t1, sess.ID+"-dated")
		outD1 := datedEnv.dispatchRequest(ctx, mkDatedReq(today1, day1Rev, false))
		testutil.FailErr(t, "validate dated day 1", providerwire.ValidateBreakLedger(outD1.obs))

		datedEnv.clk.Advance(t2.Sub(t1))
		outD1Same := datedEnv.dispatchRequest(ctx, mkDatedReq(today2, day1Rev, false))
		testutil.FailErr(t, "validate dated same-day without receipt", providerwire.ValidateBreakLedger(outD1Same.obs))
		if outD1Same.obs.StandingChanged || outD1Same.obs.UnattributedEdits != 0 || len(outD1Same.obs.SemanticChanges) != 0 {
			t.Fatalf("dated same-day control expected no standing change or edits, got %+v", outD1Same.obs)
		}

		// Next-day observation WITHOUT receipt must preserve physical conservation
		// while recording an unattributed standing semantic change on standing:system_prompt.
		unattrEnv := newPC08DispatchEnv(t, t1, sess.ID+"-dated-unattr")
		_ = unattrEnv.dispatchRequest(ctx, mkDatedReq(today1, day1Rev, false))
		unattrEnv.clk.Advance(tNext.Sub(t1))
		outUnattr := unattrEnv.dispatchRequest(ctx, mkDatedReq(todayN, day2Rev, false))
		testutil.FailErr(t, "validate dated day 2 unattributed physical conservation", providerwire.ValidateBreakLedger(outUnattr.obs))
		if !outUnattr.obs.StandingChanged || outUnattr.obs.UnattributedEdits != 1 {
			t.Fatalf("dated standing change without receipt expected StandingChanged=true and UnattributedEdits=1, got %+v", outUnattr.obs)
		}
		foundUnattrStanding := false
		for _, ch := range outUnattr.obs.SemanticChanges {
			if ch.Tier == string(modelcall.PromptSourceTierStanding) &&
				ch.SourceID == "standing:system_prompt" &&
				ch.Unattributed &&
				ch.Cause == observability.BreakCauseHostEdit {
				foundUnattrStanding = true
				break
			}
		}
		if !foundUnattrStanding {
			t.Fatalf("dated standing change without receipt missing unattributed standing:system_prompt edit in %+v", outUnattr.obs.SemanticChanges)
		}

		// Next-day observation WITH scoped dated-standing receipt preserves physical
		// conservation and attributes the standing:system_prompt change to the receipt.
		datedEnv.clk.Advance(tNext.Sub(t2))
		outD2 := datedEnv.dispatchRequest(ctx, mkDatedReq(todayN, day2Rev, true))
		testutil.FailErr(t, "validate dated day 2 with receipt", providerwire.ValidateBreakLedger(outD2.obs))
		if !outD2.obs.StandingChanged || outD2.obs.UnattributedEdits != 0 {
			t.Fatalf("dated day 2 expected attributed standing change, got %+v", outD2.obs)
		}
		foundAttrStanding := false
		for _, ch := range outD2.obs.SemanticChanges {
			if ch.Tier == string(modelcall.PromptSourceTierStanding) &&
				ch.SourceID == "standing:system_prompt" &&
				!ch.Unattributed &&
				ch.Cause == observability.BreakCauseAuthorizedChange &&
				ch.ReceiptKind == string(modelcall.ReceiptStandingDecision) &&
				ch.ReceiptReason == "dated_standing_rollover" {
				foundAttrStanding = true
				break
			}
		}
		if !foundAttrStanding {
			t.Fatalf("dated day 2 with receipt missing matched scoped standing_decision attribution in %+v", outD2.obs.SemanticChanges)
		}
	})
}
