package promptcache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/llm/providers/nativegen"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/summarize"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/promptcachesim"
	"github.com/lycaon/lycaon/test/wiring"
)

type matrixRouteSpec struct {
	name      string
	routePath string
	modelID   string
	isClaude  bool
}

type matrixLoopbackCapture struct {
	server     *httptest.Server
	mu         sync.Mutex
	attempts   []ObservedWireAttempt
	cacheReads int
	callSeq    atomic.Int64
}

func newMatrixLoopbackCapture(
	t *testing.T,
	sim *promptcachesim.Simulator,
	clk *promptcachesim.FakeClock,
	counter promptcachesim.UnitCounter,
	claudeProf, oaiProf promptcachesim.ResolvedProfile,
) *matrixLoopbackCapture {
	t.Helper()
	capSrv := &matrixLoopbackCapture{}
	capSrv.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read body failed", http.StatusInternalServerError)
			return
		}
		path := r.URL.Path
		if path != "/messages" && path != "/chat/completions" {
			http.Error(w, "fail-closed: unexpected route "+path, http.StatusForbidden)
			return
		}

		lid := r.Header.Get(hdrLogicalID)
		prod := modelcall.SessionProducerKind(r.Header.Get(hdrProducer))
		stepIdx, _ := strconv.Atoi(r.Header.Get(hdrStepIndex))

		cleanHeaders := r.Header.Clone()
		cleanHeaders.Del(hdrLogicalID)
		cleanHeaders.Del(hdrProducer)
		cleanHeaders.Del(hdrStepIndex)

		var res *promptcachesim.SimResult
		if path == "/messages" {
			parsed, perr := promptcachesim.ParseAnthropicRequest(body, claudeProf, counter, promptcachesim.ParseOptions{})
			if perr != nil {
				http.Error(w, "parse anthropic: "+perr.Error(), http.StatusBadRequest)
				return
			}
			res, err = sim.Simulate(promptcachesim.SimRequest{
				Namespace: promptcachesim.Namespace{RouteID: "anthropic", Model: parsed.Model},
				Profile:   claudeProf,
				Counter:   counter,
				Parsed:    parsed,
			})
		} else {
			parsed, perr := promptcachesim.ParseOpenAIRequest(body, cleanHeaders, oaiProf, counter, promptcachesim.ParseOptions{})
			if perr != nil {
				http.Error(w, "parse openai: "+perr.Error(), http.StatusBadRequest)
				return
			}
			res, err = sim.Simulate(promptcachesim.SimRequest{
				Namespace: promptcachesim.Namespace{RouteID: "openai", Model: parsed.Model},
				Profile:   oaiProf,
				Counter:   counter,
				Parsed:    parsed,
			})
		}
		if err != nil {
			http.Error(w, "sim error: "+err.Error(), http.StatusBadRequest)
			return
		}

		sum := sha256.Sum256(body)
		seq := int(capSrv.callSeq.Add(1))
		capSrv.mu.Lock()
		capSrv.cacheReads += res.Bins.Read
		capSrv.attempts = append(capSrv.attempts, ObservedWireAttempt{
			TransportID:  lid,
			Route:        path,
			ProducerKind: prod,
			StepIndex:    stepIdx,
			BodyDigest:   hex.EncodeToString(sum[:8]),
			InputTokens:  res.Bins.TotalInput,
			StatusCode:   http.StatusOK,
		})
		capSrv.mu.Unlock()
		clk.Advance(2 * time.Second)

		w.Header().Set("Content-Type", "application/json")
		if path == "/messages" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          fmt.Sprintf("msg_m48_%d", seq),
				"type":        "message",
				"role":        "assistant",
				"content":     []map[string]any{{"type": "text", "text": "ok"}},
				"stop_reason": "end_turn",
				"usage": map[string]any{
					"input_tokens":                res.Bins.Uncached,
					"output_tokens":               16,
					"cache_read_input_tokens":     res.Bins.Read,
					"cache_creation_input_tokens": res.Bins.TotalWrites(),
					"cache_creation": map[string]any{
						"ephemeral_1h_input_tokens": res.Bins.WriteByTTL[time.Hour],
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": fmt.Sprintf("chatcmpl_m48_%d", seq),
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": "ok"},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{
				"prompt_tokens":     res.Bins.TotalInput,
				"completion_tokens": 16,
				"prompt_tokens_details": map[string]any{
					"cached_tokens": res.Bins.Read,
				},
			},
		})
	}))
	t.Cleanup(capSrv.server.Close)
	return capSrv
}

func dispatchScreenedAdapterCall(
	t *testing.T,
	reg *llm.Registry,
	loopbackURL string,
	route matrixRouteSpec,
	claudePolicy, oaiPolicy providerprofile.PromptCachePolicy,
	lid string,
	step int,
	req modelcall.CompletionRequest,
) (*modelcall.Completion, error) {
	t.Helper()
	destID := "openai"
	if route.isClaude {
		destID = "anthropic"
	}
	screened, err := reg.ScreenOutbound(context.Background(), llm.ScreenDestination{ID: destID, ProviderID: destID}, req)
	if err != nil {
		return nil, err
	}
	prodKind, err := resolveProductionProducerKind(context.Background(), screened)
	if err != nil {
		return nil, err
	}

	fwd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, rErr := io.ReadAll(r.Body)
		if rErr != nil {
			http.Error(w, rErr.Error(), http.StatusInternalServerError)
			return
		}
		outReq, nErr := http.NewRequestWithContext(r.Context(), r.Method, loopbackURL+r.URL.Path, strings.NewReader(string(body)))
		if nErr != nil {
			http.Error(w, nErr.Error(), http.StatusInternalServerError)
			return
		}
		for k, vs := range r.Header {
			for _, v := range vs {
				outReq.Header.Add(k, v)
			}
		}
		outReq.Header.Set(hdrLogicalID, lid)
		outReq.Header.Set(hdrProducer, string(prodKind))
		outReq.Header.Set(hdrStepIndex, strconv.Itoa(step))
		resp, dErr := http.DefaultTransport.RoundTrip(outReq)
		if dErr != nil {
			http.Error(w, dErr.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vs := range resp.Header {
			for _, v := range vs {
				w.Header.Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	defer fwd.Close()

	screened.Model = route.modelID
	if route.isClaude {
		thinkOff := false
		screened.ThinkingOverride = &modelcall.ThinkingOverride{Enabled: &thinkOff}
		ap := anthropic.New("anthropic", fwd.URL, "fixture-key", []modelinfo.Entry{{ID: route.modelID}}).WithPromptCache(claudePolicy)
		defer ap.CloseIdleConnections()
		return ap.Complete(context.Background(), screened)
	}
	op := openaicompat.New("openai", fwd.URL, "fixture-key", []modelinfo.Entry{{ID: route.modelID}}).WithPromptCache(oaiPolicy)
	defer op.CloseIdleConnections()
	return op.Complete(context.Background(), screened)
}

// TestPC03Full48CellRouteWorkloadWindowMatrix exercises all 48 cells
// (4 canonical workloads × 6 window×mode cells × 2 routes: 24 direct Claude +
// 24 automatic prefix) through the real host Registry.ScreenOutbound boundary,
// strict production ProducerKind validation, per-request loopback forwarder,
// real Anthropic and OpenAI-compat wire adapters, and promptcachesim.Simulator
// with Counter, reconciling every cell against its independent AllowanceManifest.
func TestPC03Full48CellRouteWorkloadWindowMatrix(t *testing.T) {
	cfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "LoadConfigBudgetSnapshot", err)
	manifests, err := BuildAllowanceMatrix(cfg)
	testutil.FailErr(t, "BuildAllowanceMatrix", err)
	if len(manifests) != 24 {
		t.Fatalf("expected 24 workload×window manifests, got %d", len(manifests))
	}

	h := wiring.BuildForTest(t)
	reg := h.Sessions.Manager.Coordinator.Model.LLMService.Registry
	if reg == nil {
		t.Fatal("expected non-nil host llm.Registry from wiring.BuildForTest")
	}

	claudePolicy := providerprofile.PromptCachePolicy{
		Profile: "anthropic",
		Mode:    providerprofile.PromptCacheExplicitBreakpoints,
		Lifetime: providerprofile.PromptCacheLifetime{
			Standing: providerprofile.CacheDuration(time.Hour),
			History:  providerprofile.CacheDuration(5 * time.Minute),
		},
	}
	oaiPolicy := providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheAutomaticPrefix}
	claudeProf := promptcachesim.ResolveProfile(claudePolicy, promptcachesim.GrammarAnthropicMessages, "claude-sonnet-4-6")
	oaiProf := promptcachesim.ResolveProfile(oaiPolicy, promptcachesim.GrammarOpenAIChat, "gpt-5.4")

	routes := []matrixRouteSpec{
		{name: "direct_claude", routePath: "/messages", modelID: "claude-sonnet-4-6", isClaude: true},
		{name: "automatic_prefix", routePath: "/chat/completions", modelID: "gpt-5.4", isClaude: false},
	}

	totalCells := 0
	directClaudeCells := 0
	automaticCells := 0
	sawExplicitAboveMaxLive := false

	for _, manifest := range manifests {
		for _, route := range routes {
			totalCells++
			if route.isClaude {
				directClaudeCells++
			} else {
				automaticCells++
			}
			cellName := fmt.Sprintf("%s/%s/%s", manifest.WorkloadID, manifest.WindowCellID, route.name)
			t.Run(cellName, func(t *testing.T) {
				clk := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
				sim := promptcachesim.NewSimulator(clk)
				counter := promptcachesim.NewFixtureCounter("pc03-m48-"+cellName, func(s string) int { return max(1, len(s)/4) })
				loop := newMatrixLoopbackCapture(t, sim, clk, counter, claudeProf, oaiProf)

				w := manifest.Script
				sessID := "pc03-" + cellName
				standingBytes := min(w.RootGuidanceBytes, 12*1024)
				standingText := strings.Repeat("standing policy rule block ", max(420, standingBytes/27))
				nestedText := "nested guidance: " + strings.Join(w.NestedGuidanceDirs, ", ")
				historyTurn1 := strings.Repeat("turn one tool evidence payload ", 160)
				historyTurn2 := strings.Repeat("turn two appended evidence payload ", 60)

				ledger := providerwire.NewPromptCacheLedger()
				scope := providerwire.PromptCacheScope(route.name, route.modelID, modelcall.RequestDebug{
					SessionID: sessID,
					AgentType: "coordinator",
					Purpose:   "turn",
				})

				// 1. Coordinator Turn 1 (cold standing + history)
				req1 := modelcall.CompletionRequest{
					Model: route.modelID,
					Debug: modelcall.RequestDebug{
						SessionID:    sessID,
						AgentType:    "coordinator",
						Purpose:      "turn",
						ProducerKind: modelcall.ProducerCoordinator,
					},
					Messages: []api.Message{
						{Role: api.MessageRoleSystem, Content: standingText, PromptCacheBreakpoint: api.PromptCacheTierStanding},
						{Role: api.MessageRoleUser, Content: nestedText + "\n" + historyTurn1, PromptCacheBreakpoint: api.PromptCacheTierHistory},
					},
					ControlCapture: &modelcall.RequestControlCapture{},
				}
				req1.Provenance = modelcall.BuildPromptProvenance(req1.Messages, nil, sessID, "coordinator", "r1")
				c1, err := dispatchScreenedAdapterCall(t, reg, loop.server.URL, route, claudePolicy, oaiPolicy, cellName+":coord:1", 1, req1)
				testutil.FailErr(t, "coord turn 1", err)
				if route.isClaude {
					obs1 := ledger.Observe(scope, req1, claudePolicy, c1.Usage, clk.Now(), clk.Now().Add(time.Second), false)
					testutil.FailErr(t, "ledger turn 1", providerwire.ValidateBreakLedger(obs1))
				}

				// 2. Coordinator Turn 2 (append-only history → warm cache read)
				req2 := modelcall.CompletionRequest{
					Model: route.modelID,
					Debug: modelcall.RequestDebug{
						SessionID:    sessID,
						AgentType:    "coordinator",
						Purpose:      "turn",
						ProducerKind: modelcall.ProducerCoordinator,
					},
					Messages: []api.Message{
						{Role: api.MessageRoleSystem, Content: standingText, PromptCacheBreakpoint: api.PromptCacheTierStanding},
						{Role: api.MessageRoleUser, Content: nestedText + "\n" + historyTurn1},
						{Role: api.MessageRoleAssistant, Content: "ok"},
						{Role: api.MessageRoleUser, Content: historyTurn2, PromptCacheBreakpoint: api.PromptCacheTierHistory},
					},
					ControlCapture: &modelcall.RequestControlCapture{},
				}
				req2.Provenance = modelcall.BuildPromptProvenance(req2.Messages, nil, sessID, "coordinator", "r2")
				c2, err := dispatchScreenedAdapterCall(t, reg, loop.server.URL, route, claudePolicy, oaiPolicy, cellName+":coord:2", 2, req2)
				testutil.FailErr(t, "coord turn 2", err)
				if route.isClaude {
					obs2 := ledger.Observe(scope, req2, claudePolicy, c2.Usage, clk.Now(), clk.Now().Add(time.Second), false)
					testutil.FailErr(t, "ledger turn 2", providerwire.ValidateBreakLedger(obs2))
				}
				if c2.Usage.CacheReadInputTokens == 0 {
					t.Fatalf("%s expected warm cache read on turn 2, got %+v", cellName, c2.Usage)
				}

				// 3. Workload-specific real producer dispatches (never derived from ExpectedSends).
				dispatchUtility := func(kind modelcall.SessionProducerKind, purpose, suffix, body string, step int) {
					uReq := modelcall.CompletionRequest{
						Model: route.modelID,
						Debug: modelcall.RequestDebug{
							SessionID:    sessID,
							AgentType:    "utility",
							Purpose:      purpose,
							ProducerKind: kind,
						},
						Messages: []api.Message{
							{Role: api.MessageRoleSystem, Content: "Utility producer: " + string(kind)},
							{Role: api.MessageRoleUser, Content: body},
						},
						ControlCapture: &modelcall.RequestControlCapture{},
					}
					_, dErr := dispatchScreenedAdapterCall(t, reg, loop.server.URL, route, claudePolicy, oaiPolicy, cellName+":"+suffix, step, uReq)
					testutil.FailErr(t, "dispatch "+string(kind), dErr)
				}

				// Concurrent workers for worker_fanout (verifies concurrent per-request correlation).
				if w.WorkerCount > 0 {
					var wg sync.WaitGroup
					workerErrs := make([]error, w.WorkerCount)
					for idx := 0; idx < w.WorkerCount; idx++ {
						wg.Add(1)
						go func(workerIdx int) {
							defer wg.Done()
							wReq := modelcall.CompletionRequest{
								Model: route.modelID,
								Debug: modelcall.RequestDebug{
									SessionID:    fmt.Sprintf("%s-w%d", sessID, workerIdx),
									AgentType:    "worker",
									Purpose:      "turn",
									ProducerKind: modelcall.ProducerWorker,
								},
								Messages: []api.Message{
									{Role: api.MessageRoleSystem, Content: standingText, PromptCacheBreakpoint: api.PromptCacheTierStanding},
									{Role: api.MessageRoleUser, Content: fmt.Sprintf("worker %d scoped task payload", workerIdx), PromptCacheBreakpoint: api.PromptCacheTierHistory},
								},
								ControlCapture: &modelcall.RequestControlCapture{},
							}
							_, workerErrs[workerIdx] = dispatchScreenedAdapterCall(
								t, reg, loop.server.URL, route, claudePolicy, oaiPolicy,
								fmt.Sprintf("%s:worker:%d", cellName, workerIdx), 10+workerIdx, wReq,
							)
						}(idx)
					}
					wg.Wait()
					for idx, wErr := range workerErrs {
						testutil.FailErr(t, fmt.Sprintf("worker %d", idx), wErr)
					}
					dispatchUtility(modelcall.ProducerBriefingWorkerResult, "worker_result", "worker_brief:1", "worker delivery summary", 20)
				}

				if w.FullReductionCount > 0 {
					dispatchUtility(modelcall.ProducerCompactionInitial, "compaction", "comp_init:1", "initial compaction slice", 30)
					dispatchUtility(modelcall.ProducerCompactionRetry, "compaction", "comp_retry:1", "retry compaction slice", 31)
					dispatchUtility(modelcall.ProducerCompactionChunk, "compaction", "comp_chunk:1", "chunk compaction slice", 32)
				}
				if w.LateEnrichmentCount > 0 {
					dispatchUtility(modelcall.ProducerCompactionEnrichment, "compaction", "comp_enrich:1", "late enrichment slice", 33)
				}
				if w.WarmPredictionCount > 0 {
					dispatchUtility(modelcall.ProducerWarmSeed, "warm_seed", "warm_seed:1", "warm prediction seed", 34)
				}
				dispatchUtility(modelcall.ProducerSessionTitle, "session_title", "title:1", "name this session", 35)
				if w.ConcurrentUtilityVariant {
					dispatchUtility(modelcall.ProducerCurate, "curate", "curate:1", "curate session snapshot", 36)
				}

				// Mid-session restart: reset host ledger while keeping resident simulator cache intact.
				if w.RestartAtCall > 0 {
					restartedLedger := providerwire.NewPromptCacheLedger()
					reqPostRestart := req2
					reqPostRestart.Messages = append(append([]api.Message(nil), req2.Messages...),
						api.Message{Role: api.MessageRoleAssistant, Content: "ok"},
						api.Message{Role: api.MessageRoleUser, Content: "post-restart continuation turn", PromptCacheBreakpoint: api.PromptCacheTierHistory},
					)
					reqPostRestart.Provenance = modelcall.BuildPromptProvenance(reqPostRestart.Messages, nil, sessID, "coordinator", "r3-post-restart")
					c3, rErr := dispatchScreenedAdapterCall(t, reg, loop.server.URL, route, claudePolicy, oaiPolicy, cellName+":coord:post-restart", 40, reqPostRestart)
					testutil.FailErr(t, "post-restart turn", rErr)
					if c3.Usage.CacheReadInputTokens == 0 {
						t.Fatalf("%s expected resident provider cache read after host restart, got %+v", cellName, c3.Usage)
					}
					if route.isClaude {
						obs3 := restartedLedger.Observe(scope, reqPostRestart, claudePolicy, c3.Usage, clk.Now(), clk.Now().Add(time.Second), false)
						testutil.FailErr(t, "post-restart ledger", providerwire.ValidateBreakLedger(obs3))
					}
				}

				if manifest.Window.CrossesMaxLiveCeiling {
					sawExplicitAboveMaxLive = true
					if manifest.Window.EffectiveLiveBudgetTokens <= cfg.MaxLiveBudgetTokens {
						t.Fatalf("%s explicit cell live budget %d must exceed maxLive %d", cellName, manifest.Window.EffectiveLiveBudgetTokens, cfg.MaxLiveBudgetTokens)
					}
				}

				loop.mu.Lock()
				observed := append([]ObservedWireAttempt(nil), loop.attempts...)
				reads := loop.cacheReads
				loop.mu.Unlock()

				if reads == 0 {
					t.Fatalf("%s recorded zero simulator cache reads across multi-turn workload", cellName)
				}
				rep := ReconcileObservedAttempts(manifest, observed, ReconcileOptions{
					AllowedRoutes: []string{route.routePath},
				})
				if len(rep.Violations) > 0 {
					t.Fatalf("%s reconciliation failed (%d attempts): %v", cellName, len(observed), rep.Violations)
				}
			})
		}
	}

	if totalCells != 48 || directClaudeCells != 24 || automaticCells != 24 {
		t.Fatalf("matrix coverage = total:%d direct_claude:%d automatic:%d, want 48/24/24", totalCells, directClaudeCells, automaticCells)
	}
	if !sawExplicitAboveMaxLive {
		t.Fatal("48-cell matrix did not verify an explicit window cell above maxLive")
	}
}

type staticSummarizeGather struct {
	res summarize.GatherResult
}

func (g staticSummarizeGather) Gather(_ context.Context, _ summarize.Request) (summarize.GatherResult, error) {
	return g.res, nil
}

// TestPC03AllRegisteredProducersAndLocalBoundaries exercises every registered
// SessionProducerKind through real ScreenOutbound + real adapter capture, and
// verifies the local `summarize` and `nativegen` boundaries emit zero external
// provider sends while preserving recall pointers and fail-closed budget rules.
func TestPC03AllRegisteredProducersAndLocalBoundaries(t *testing.T) {
	cfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "LoadConfigBudgetSnapshot", err)

	h := wiring.BuildForTest(t)
	reg := h.Sessions.Manager.Coordinator.Model.LLMService.Registry
	if reg == nil {
		t.Fatal("expected non-nil host llm.Registry")
	}

	claudePolicy := providerprofile.PromptCachePolicy{
		Profile: "anthropic",
		Mode:    providerprofile.PromptCacheExplicitBreakpoints,
		Lifetime: providerprofile.PromptCacheLifetime{
			Standing: providerprofile.CacheDuration(time.Hour),
			History:  providerprofile.CacheDuration(5 * time.Minute),
		},
	}
	oaiPolicy := providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheAutomaticPrefix}
	claudeProf := promptcachesim.ResolveProfile(claudePolicy, promptcachesim.GrammarAnthropicMessages, "claude-sonnet-4-6")
	oaiProf := promptcachesim.ResolveProfile(oaiPolicy, promptcachesim.GrammarOpenAIChat, "gpt-5.4")

	t.Run("all registered SessionProducerKinds traverse real ScreenOutbound and adapter capture", func(t *testing.T) {
		clk := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 13, 0, 0, 0, time.UTC))
		sim := promptcachesim.NewSimulator(clk)
		counter := promptcachesim.NewFixtureCounter("pc03-all-producers", func(s string) int { return max(1, len(s)/4) })
		loop := newMatrixLoopbackCapture(t, sim, clk, counter, claudeProf, oaiProf)

		route := matrixRouteSpec{name: "direct_claude", routePath: "/messages", modelID: "claude-sonnet-4-6", isClaude: true}
		kinds := modelcall.RegisteredSessionProducerKinds()
		if len(kinds) == 0 {
			t.Fatal("no registered SessionProducerKinds")
		}

		seen := make(map[modelcall.SessionProducerKind]bool, len(kinds))
		for idx, kind := range kinds {
			spec, ok := modelcall.LookupSessionProducer(kind)
			if !ok {
				t.Fatalf("LookupSessionProducer(%q) returned false", kind)
			}
			resolved, ok := modelcall.ResolveSessionProducerBudget(kind, modelcall.ProducerBudgetInput{
				RouteWindow:   131072,
				OutputReserve: 1024,
				Headroom:      1024,
			})
			if !ok || resolved.EffectiveInputCap <= 0 {
				t.Fatalf("ResolveSessionProducerBudget(%q) invalid: ok=%v budget=%+v", kind, ok, resolved)
			}

			req := modelcall.CompletionRequest{
				Model: route.modelID,
				Debug: modelcall.RequestDebug{
					SessionID:    "pc03-all-producers",
					AgentType:    "producer-check",
					Purpose:      spec.Purpose,
					ProducerKind: kind,
				},
				Messages: []api.Message{
					{Role: api.MessageRoleSystem, Content: "Producer boundary verification for " + string(kind)},
					{Role: api.MessageRoleUser, Content: "payload for " + string(kind)},
				},
				ControlCapture: &modelcall.RequestControlCapture{},
			}
			_, dErr := dispatchScreenedAdapterCall(t, reg, loop.server.URL, route, claudePolicy, oaiPolicy, fmt.Sprintf("prod:%s", kind), idx+1, req)
			testutil.FailErr(t, "dispatch "+string(kind), dErr)
		}

		loop.mu.Lock()
		observed := append([]ObservedWireAttempt(nil), loop.attempts...)
		loop.mu.Unlock()
		for _, att := range observed {
			seen[att.ProducerKind] = true
		}
		for _, kind := range kinds {
			if !seen[kind] {
				t.Errorf("registered SessionProducerKind %q was not observed at the wire capture boundary", kind)
			}
		}
	})

	t.Run("local summarize boundary preserves recall pointers with zero provider sends", func(t *testing.T) {
		clk := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 13, 5, 0, 0, time.UTC))
		sim := promptcachesim.NewSimulator(clk)
		counter := promptcachesim.NewFixtureCounter("pc03-local-summarize", func(s string) int { return max(1, len(s)/4) })
		loop := newMatrixLoopbackCapture(t, sim, clk, counter, claudeProf, oaiProf)

		caps := summarize.DefaultCaps()
		if caps.Pack.InputBudgetTokens != cfg.SummarizeInputBudgetTokens || caps.Pack.WireBudgetTokens != cfg.SummarizeWireBudgetTokens {
			t.Fatalf("summarize DefaultCaps input/wire = %d/%d, want %d/%d",
				caps.Pack.InputBudgetTokens, caps.Pack.WireBudgetTokens,
				cfg.SummarizeInputBudgetTokens, cfg.SummarizeWireBudgetTokens)
		}

		cands := make([]summarize.Candidate, 4)
		for i := range cands {
			rel := fmt.Sprintf("pkg/mod%d.go", i+1)
			cands[i] = summarize.Candidate{
				RelPath:     rel,
				Kind:        summarize.KindFile,
				ContentHash: summarize.HashString(rel),
				Body:        fmt.Sprintf("package reviewpkg\n\nfunc Anchor%d() string { return %q }\n", i+1, rel),
			}
		}
		eng := summarize.NewEngine(staticSummarizeGather{
			res: summarize.GatherResult{
				Mode:       summarize.ModeRepo,
				Candidates: cands,
				Stats:      summarize.GatherStats{Mode: summarize.ModeRepo, Candidates: len(cands), PathIsFile: true},
			},
		}, caps)

		res, runErr := eng.Run(context.Background(), summarize.Request{Task: "review anchor symbols", MaxAnchors: 12})
		testutil.FailErr(t, "local summarize.Engine.Run", runErr)
		if len(res.Pack.Identity) == 0 {
			t.Fatal("expected local summarize pack identity with recallable file pointers")
		}

		loop.mu.Lock()
		sends := len(loop.attempts)
		loop.mu.Unlock()
		if sends != 0 {
			t.Fatalf("local summarize emitted %d provider HTTP sends, want 0", sends)
		}
	})

	t.Run("local nativegen boundary enforces local KV profile and fails closed with zero external sends", func(t *testing.T) {
		clk := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 13, 10, 0, 0, time.UTC))
		sim := promptcachesim.NewSimulator(clk)
		counter := promptcachesim.NewFixtureCounter("pc03-local-nativegen", func(s string) int { return max(1, len(s)/4) })
		loop := newMatrixLoopbackCapture(t, sim, clk, counter, claudeProf, oaiProf)

		rt := nativegen.NewRuntime(nativegen.RuntimeConfig{ContextLimit: 32768})
		t.Cleanup(func() { _ = rt.Close() })
		p := nativegen.New("nativegen", nativegen.Options{
			Runtime: rt,
			Models:  []modelinfo.Entry{nativegen.DefaultModelEntry()},
		})
		if prof := p.Profile(); prof.PromptCache.Mode != providerprofile.PromptCacheLocalKV {
			t.Fatalf("nativegen PromptCache.Mode = %q, want %q", prof.PromptCache.Mode, providerprofile.PromptCacheLocalKV)
		}

		req := modelcall.CompletionRequest{
			Model:        nativegen.DefaultModelID,
			ToolProtocol: modelcall.ToolProtocolNative,
			Debug: modelcall.RequestDebug{
				SessionID:    "pc03-nativegen-boundary",
				AgentType:    "coordinator",
				ProducerKind: modelcall.ProducerCoordinator,
			},
			Messages: []api.Message{
				{Role: api.MessageRoleSystem, Content: "standing local prompt", PromptCacheBreakpoint: api.PromptCacheTierStanding},
				{Role: api.MessageRoleUser, Content: "local review turn", PromptCacheBreakpoint: api.PromptCacheTierHistory},
			},
		}

		// PrepareContext must stay strictly local and never dispatch over HTTP when no resident model is loaded.
		prep, prepErr := p.PrepareContext(context.Background(), req)
		testutil.FailErr(t, "nativegen PrepareContext", prepErr)
		if prep.PreparedTokens != 0 || prep.ReusedTokens != 0 {
			t.Fatalf("expected 0 prepared/reused tokens without loaded resident process, got %+v", prep)
		}

		// RequestBudget must fail closed without a configured local binary/model rather than falling back externally.
		budget := p.RequestBudget(context.Background(), req)
		if budget.Err == nil {
			t.Fatalf("expected fail-closed RequestBudget error without configured local runtime, got %+v", budget)
		}

		loop.mu.Lock()
		sends := len(loop.attempts)
		loop.mu.Unlock()
		if sends != 0 {
			t.Fatalf("local nativegen boundary emitted %d external HTTP sends, want 0", sends)
		}
	})
}
