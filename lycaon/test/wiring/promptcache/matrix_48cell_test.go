package promptcache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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
	server         *httptest.Server
	mu             sync.Mutex
	attempts       []ObservedWireAttempt
	cacheReads     int
	lastStatusCode int
	lastSimErr     error
	callSeq        atomic.Int64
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
			res, err = simulateAnthropicWireStrict(sim, body, claudeProf, counter, promptcachesim.ParseOptions{HasVolatileTail: true})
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
			if err != nil {
				err = fmt.Errorf("sim error [%s]: %w", formatSanitizedWireViolations(res), err)
			}
		}
		if err != nil {
			capSrv.mu.Lock()
			capSrv.lastStatusCode = http.StatusBadRequest
			capSrv.lastSimErr = err
			capSrv.mu.Unlock()
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		sum := sha256.Sum256(body)
		seq := int(capSrv.callSeq.Add(1))
		capSrv.mu.Lock()
		capSrv.lastStatusCode = http.StatusOK
		capSrv.lastSimErr = nil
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
				w.Header().Add(k, v)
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

// verifyExplicitCellExceededAutoCap requires at least one observed legal wire
// send in an explicit window cell to measure strictly above autoCap tokens.
func verifyExplicitCellExceededAutoCap(observed []ObservedWireAttempt, autoCap int) error {
	maxMeasured := 0
	for _, att := range observed {
		if att.InputTokens > maxMeasured {
			maxMeasured = att.InputTokens
		}
		if att.InputTokens > autoCap {
			return nil
		}
	}
	return fmt.Errorf("no observed send exceeded automatic cap %d (max measured input tokens = %d)", autoCap, maxMeasured)
}

// buildAdapterExactManifest clones the independent AllowanceManifest's per-kind
// token ceilings and budget sources while setting exact expected send counts
// for the adapter-level cell execution so EnforceExactCounts: true catches any
// missing or extra send.
func buildAdapterExactManifest(base AllowanceManifest, expectedCounts map[modelcall.SessionProducerKind]int) AllowanceManifest {
	out := base
	out.SendInventory = make([]ProducerOccurrenceAllowance, 0, len(base.SendInventory))
	for _, item := range base.SendInventory {
		if n, ok := expectedCounts[item.Kind]; ok && n > 0 {
			copyItem := item
			copyItem.ExpectedSends = n
			copyItem.ExpectedAttempts = n
			copyItem.ExpectedPreSendRefusals = 0
			out.SendInventory = append(out.SendInventory, copyItem)
		}
	}
	return out
}

// TestPC03Adapter48CellRouteWorkloadWindowMatrix is the adapter-level 48-cell
// sweep (4 canonical workloads × 6 window×mode cells × 2 routes: 24 direct
// Claude + 24 automatic prefix) through the real host Registry.ScreenOutbound
// boundary, strict production ProducerKind validation, per-request loopback
// forwarder, real Anthropic and OpenAI-compat wire adapters, and
// promptcachesim.Simulator with Counter. Host-entry-point execution, recall
// recovery, and real service/store restart are covered separately in
// TestPC03RE04HostSmokeAndNegativeControl, TestPC03RE04Review40CallCell, and
// TestPC03RE04HostRestartBoundary.
func TestPC03Adapter48CellRouteWorkloadWindowMatrix(t *testing.T) {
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
	oaiProf := promptcachesim.ResolveProfile(oaiPolicy, promptcachesim.GrammarOpenAIChat, "gpt-5.4", promptcachesim.WithResidency(pc03OpenAIResidency()))

	autoRoute := matrixRouteSpec{name: "automatic_prefix", routePath: "/chat/completions", modelID: "gpt-5.4", isClaude: false}
	claudeRoute := matrixRouteSpec{name: "direct_claude", routePath: "/messages", modelID: "claude-sonnet-4-6", isClaude: true}

	completedAutomaticCells := 0
	rejectedPrePC07DirectClaudeCells := 0
	sawExplicitAboveMaxLive := false
	var explicitAbovePayload string

	// Positive qualifying sweep: all 24 automatic-prefix cells execute end-to-end
	// through real Registry.ScreenOutbound + openaicompat + strict promptcachesim.
	for _, manifest := range manifests {
		route := autoRoute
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

			expectedCounts := map[modelcall.SessionProducerKind]int{
				modelcall.ProducerCoordinator:  2,
				modelcall.ProducerSessionTitle: 1,
			}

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
			obs1 := ledger.Observe(scope, req1, oaiPolicy, c1.Usage, clk.Now(), clk.Now().Add(time.Second), false)
			testutil.FailErr(t, "ledger turn 1", providerwire.ValidateBreakLedger(obs1))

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
			obs2 := ledger.Observe(scope, req2, oaiPolicy, c2.Usage, clk.Now(), clk.Now().Add(time.Second), false)
			testutil.FailErr(t, "ledger turn 2", providerwire.ValidateBreakLedger(obs2))
			if c2.Usage.CacheReadInputTokens == 0 {
				t.Fatalf("%s expected warm cache read on turn 2, got %+v", cellName, c2.Usage)
			}

			// 3. Explicit 1M window proof: send a real legal payload whose
			// measured simulator input tokens exceed cfg.MaxLiveBudgetTokens (196608).
			if manifest.Window.CrossesMaxLiveCeiling {
				if explicitAbovePayload == "" {
					// ~205,000 tokens under the 4-chars/token fixture counter (> 196608, < 786432).
					explicitAbovePayload = strings.Repeat("explicit window sustained evidence block ", 20500)
				}
				reqExplicit := modelcall.CompletionRequest{
					Model: route.modelID,
					Debug: modelcall.RequestDebug{
						SessionID:    sessID,
						AgentType:    "coordinator",
						Purpose:      "turn",
						ProducerKind: modelcall.ProducerCoordinator,
					},
					Messages: []api.Message{
						{Role: api.MessageRoleSystem, Content: standingText, PromptCacheBreakpoint: api.PromptCacheTierStanding},
						{Role: api.MessageRoleUser, Content: explicitAbovePayload, PromptCacheBreakpoint: api.PromptCacheTierHistory},
					},
					ControlCapture: &modelcall.RequestControlCapture{},
				}
				_, eErr := dispatchScreenedAdapterCall(t, reg, loop.server.URL, route, claudePolicy, oaiPolicy, cellName+":coord:explicit-above-cap", 3, reqExplicit)
				testutil.FailErr(t, "explicit above-cap turn", eErr)
				expectedCounts[modelcall.ProducerCoordinator]++
			}

			// 4. Workload-specific real producer dispatches (never derived from ExpectedSends).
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
				expectedCounts[modelcall.ProducerWorker] = w.WorkerCount
				dispatchUtility(modelcall.ProducerBriefingWorkerResult, "worker_result", "worker_brief:1", "worker delivery summary", 20)
				expectedCounts[modelcall.ProducerBriefingWorkerResult] = 1
			}

			if w.FullReductionCount > 0 {
				dispatchUtility(modelcall.ProducerCompactionInitial, "compaction", "comp_init:1", "initial compaction slice", 30)
				dispatchUtility(modelcall.ProducerCompactionRetry, "compaction", "comp_retry:1", "retry compaction slice", 31)
				dispatchUtility(modelcall.ProducerCompactionChunk, "compaction", "comp_chunk:1", "chunk compaction slice", 32)
				expectedCounts[modelcall.ProducerCompactionInitial] = 1
				expectedCounts[modelcall.ProducerCompactionRetry] = 1
				expectedCounts[modelcall.ProducerCompactionChunk] = 1
			}
			if w.LateEnrichmentCount > 0 {
				dispatchUtility(modelcall.ProducerCompactionEnrichment, "compaction", "comp_enrich:1", "late enrichment slice", 33)
				expectedCounts[modelcall.ProducerCompactionEnrichment] = 1
			}
			if w.WarmPredictionCount > 0 {
				dispatchUtility(modelcall.ProducerWarmSeed, "warm_seed", "warm_seed:1", "warm prediction seed", 34)
				expectedCounts[modelcall.ProducerWarmSeed] = 1
			}
			dispatchUtility(modelcall.ProducerSessionTitle, "session_title", "title:1", "name this session", 35)
			if w.ConcurrentUtilityVariant {
				dispatchUtility(modelcall.ProducerCurate, "curate", "curate:1", "curate session snapshot", 36)
				expectedCounts[modelcall.ProducerCurate] = 1
			}

			loop.mu.Lock()
			observed := append([]ObservedWireAttempt(nil), loop.attempts...)
			reads := loop.cacheReads
			loop.mu.Unlock()

			if reads == 0 {
				t.Fatalf("%s recorded zero simulator cache reads across multi-turn workload", cellName)
			}
			if manifest.Window.CrossesMaxLiveCeiling {
				testutil.FailErr(t, cellName+" explicit cell must send measured payload above auto cap", verifyExplicitCellExceededAutoCap(observed, cfg.MaxLiveBudgetTokens))
				sawExplicitAboveMaxLive = true
			}
			exactManifest := buildAdapterExactManifest(manifest, expectedCounts)
			rep := ReconcileObservedAttempts(exactManifest, observed, ReconcileOptions{
				AllowedRoutes:      []string{route.routePath},
				EnforceExactCounts: true,
			})
			if len(rep.Violations) > 0 {
				t.Fatalf("%s reconciliation failed (%d attempts): %v", cellName, len(observed), rep.Violations)
			}
			// Count ONLY completed, reconciled qualifying cells.
			completedAutomaticCells++
		})
	}

	// Separate pre-PC07 historical Anthropic negative-control loop:
	// Pre-PC07 providerwire/prompt_cache.go:64 still sets RequestMarker:true, so
	// every direct Claude cell MUST fail strictly with typed ErrWireViolation,
	// HTTP 400, sanitized marker code, and 0 simulator cache writes. These are
	// tracked in rejectedPrePC07DirectClaudeCells and NEVER counted as qualifying
	// completed workloads.
	for _, manifest := range manifests {
		cellName := fmt.Sprintf("pre_pc07_reject/%s/%s/%s", manifest.WorkloadID, manifest.WindowCellID, claudeRoute.name)
		t.Run(cellName, func(t *testing.T) {
			clk := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
			sim := promptcachesim.NewSimulator(clk)
			counter := promptcachesim.NewFixtureCounter("pc03-prepc07-"+cellName, func(s string) int { return max(1, len(s)/4) })
			loop := newMatrixLoopbackCapture(t, sim, clk, counter, claudeProf, oaiProf)

			w := manifest.Script
			sessID := "pc03-" + cellName
			standingBytes := min(w.RootGuidanceBytes, 12*1024)
			standingText := strings.Repeat("standing policy rule block ", max(420, standingBytes/27))
			req1 := modelcall.CompletionRequest{
				Model: claudeRoute.modelID,
				Debug: modelcall.RequestDebug{
					SessionID:    sessID,
					AgentType:    "coordinator",
					Purpose:      "turn",
					ProducerKind: modelcall.ProducerCoordinator,
				},
				Messages: []api.Message{
					{Role: api.MessageRoleSystem, Content: standingText, PromptCacheBreakpoint: api.PromptCacheTierStanding},
					{Role: api.MessageRoleUser, Content: "canonical history turn", PromptCacheBreakpoint: api.PromptCacheTierHistory},
					{Role: api.MessageRoleUser, Content: "volatile tail turn"},
				},
				ControlCapture: &modelcall.RequestControlCapture{},
			}
			_, err := dispatchScreenedAdapterCall(t, reg, loop.server.URL, claudeRoute, claudePolicy, oaiPolicy, cellName+":coord:1", 1, req1)
			if err == nil {
				t.Fatalf("%s expected strict wire rejection on pre-PC07 direct Claude top-level marker, got nil error", cellName)
			}
			loop.mu.Lock()
			gotStatus := loop.lastStatusCode
			gotSimErr := loop.lastSimErr
			loop.mu.Unlock()
			if gotStatus != http.StatusBadRequest {
				t.Fatalf("%s expected HTTP 400 on strict wire rejection, got %d (client err=%v)", cellName, gotStatus, err)
			}
			if !errors.Is(gotSimErr, promptcachesim.ErrWireViolation) {
				t.Fatalf("%s expected typed promptcachesim.ErrWireViolation, got %v", cellName, gotSimErr)
			}
			if !strings.Contains(gotSimErr.Error(), "top_level_marker_covers_volatile_tail@pos=") && !strings.Contains(gotSimErr.Error(), "duplicate_marker@pos=") {
				t.Fatalf("%s expected sanitized top_level_marker_covers_volatile_tail or duplicate_marker violation, got %v", cellName, gotSimErr)
			}
			ns := promptcachesim.Namespace{RouteID: "anthropic", Model: claudeRoute.modelID}
			if evicted := sim.EvictInFlightAt(clk.Now(), ns); evicted != 0 {
				t.Fatalf("%s strict rejection must write 0 simulator cache entries, found %d", cellName, evicted)
			}
			rejectedPrePC07DirectClaudeCells++
		})
	}

	if completedAutomaticCells != 24 {
		t.Fatalf("completed qualifying automatic_prefix cells = %d, want 24", completedAutomaticCells)
	}
	if rejectedPrePC07DirectClaudeCells != 24 {
		t.Fatalf("rejected pre-PC07 direct_claude negative-control cells = %d, want 24", rejectedPrePC07DirectClaudeCells)
	}
	if !sawExplicitAboveMaxLive {
		t.Fatal("qualifying automatic_prefix matrix did not measure any legal explicit-cell wire send above maxLive")
	}
}

// TestPC03MatrixNegativeControls verifies that:
//  1. A truncated workload (missing sends) fails reconciliation under EnforceExactCounts: true.
//  2. An explicit window cell whose observed sends all stay below cfg.MaxLiveBudgetTokens
//     fails verifyExplicitCellExceededAutoCap.
func TestPC03MatrixNegativeControls(t *testing.T) {
	cfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "LoadConfigBudgetSnapshot", err)
	manifests, err := BuildAllowanceMatrix(cfg)
	testutil.FailErr(t, "BuildAllowanceMatrix", err)

	var explicitManifest AllowanceManifest
	found := false
	for _, m := range manifests {
		if m.Window.CrossesMaxLiveCeiling {
			explicitManifest = m
			found = true
			break
		}
	}
	if !found {
		t.Fatal("expected at least one explicit window cell in BuildAllowanceMatrix")
	}

	t.Run("truncated workload fails EnforceExactCounts reconciliation", func(t *testing.T) {
		exact := buildAdapterExactManifest(explicitManifest, map[modelcall.SessionProducerKind]int{
			modelcall.ProducerCoordinator:  3,
			modelcall.ProducerSessionTitle: 1,
		})
		truncated := []ObservedWireAttempt{
			{TransportID: "t1", Route: "/messages", ProducerKind: modelcall.ProducerCoordinator, StepIndex: 1, BodyDigest: "d1", InputTokens: 4000, StatusCode: http.StatusOK},
			{TransportID: "t2", Route: "/messages", ProducerKind: modelcall.ProducerCoordinator, StepIndex: 2, BodyDigest: "d2", InputTokens: 4200, StatusCode: http.StatusOK},
			{TransportID: "t3", Route: "/messages", ProducerKind: modelcall.ProducerSessionTitle, StepIndex: 3, BodyDigest: "d3", InputTokens: 512, StatusCode: http.StatusOK},
		}
		rep := ReconcileObservedAttempts(exact, truncated, ReconcileOptions{
			AllowedRoutes:      []string{"/messages"},
			EnforceExactCounts: true,
		})
		joined := strings.Join(rep.Violations, "\n")
		if !strings.Contains(joined, "missing logical sends (2 < expected 3)") {
			t.Fatalf("expected truncated workload missing logical sends violation, got:\n%s", joined)
		}
	})

	t.Run("explicit cell staying below automatic cap fails measured cap proof", func(t *testing.T) {
		belowCapObserved := []ObservedWireAttempt{
			{TransportID: "e1", Route: "/messages", ProducerKind: modelcall.ProducerCoordinator, StepIndex: 1, BodyDigest: "d1", InputTokens: 64000, StatusCode: http.StatusOK},
			{TransportID: "e2", Route: "/messages", ProducerKind: modelcall.ProducerCoordinator, StepIndex: 2, BodyDigest: "d2", InputTokens: cfg.MaxLiveBudgetTokens, StatusCode: http.StatusOK},
		}
		err := verifyExplicitCellExceededAutoCap(belowCapObserved, cfg.MaxLiveBudgetTokens)
		if err == nil || !strings.Contains(err.Error(), "no observed send exceeded automatic cap") {
			t.Fatalf("expected explicit-below-cap failure, got %v", err)
		}
	})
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
	oaiProf := promptcachesim.ResolveProfile(oaiPolicy, promptcachesim.GrammarOpenAIChat, "gpt-5.4", promptcachesim.WithResidency(pc03OpenAIResidency()))

	t.Run("all registered SessionProducerKinds traverse real ScreenOutbound and adapter capture", func(t *testing.T) {
		clk := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 13, 0, 0, 0, time.UTC))
		sim := promptcachesim.NewSimulator(clk)
		counter := promptcachesim.NewFixtureCounter("pc03-all-producers", func(s string) int { return max(1, len(s)/4) })
		loop := newMatrixLoopbackCapture(t, sim, clk, counter, claudeProf, oaiProf)

		route := matrixRouteSpec{name: "automatic_prefix", routePath: "/chat/completions", modelID: "gpt-5.4", isClaude: false}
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
