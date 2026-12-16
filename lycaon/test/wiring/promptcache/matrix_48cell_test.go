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
	"github.com/lycaon/lycaon/internal/summarize"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/promptcachesim"
	"github.com/lycaon/lycaon/test/wiring"
)

type matrixRouteSpec struct {
	name      string
	routeID   string
	routePath string
	modelID   string
	isClaude  bool
}

type matrixLoopbackCapture struct {
	server         *httptest.Server
	mu             sync.Mutex
	attempts       []ObservedWireAttempt
	wireRecords    []capturedWireRecord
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
	expectedRouteID, expectedModel string,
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

		lid, prod, stepIdx, routeID := extractRequestCorrelation(r)

		var res *promptcachesim.SimResult
		if path == "/messages" {
			res, err = simulateAnthropicWireStrict(sim, body, claudeProf, counter, promptcachesim.ParseOptions{HasVolatileTail: true}, routeID, expectedRouteID, expectedModel)
		} else {
			res, err = simulateOpenAIWireStrict(sim, body, r.Header, oaiProf, counter, routeID, expectedRouteID, expectedModel)
		}
		if err != nil {
			capSrv.mu.Lock()
			capSrv.lastStatusCode = http.StatusBadRequest
			capSrv.lastSimErr = err
			capSrv.mu.Unlock()
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		feats, fErr := inspectWireRequestBody(path, body)
		if fErr != nil {
			http.Error(w, fErr.Error(), http.StatusBadRequest)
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
			RouteID:      routeID,
			Model:        res.Model,
			EndpointPath: path,
			ProducerKind: prod,
			StepIndex:    stepIdx,
			BodyDigest:   hex.EncodeToString(sum[:8]),
			InputTokens:  res.Bins.TotalInput,
			StatusCode:   http.StatusOK,
		})
		capSrv.wireRecords = append(capSrv.wireRecords, capturedWireRecord{
			TransportID:  lid,
			ProducerKind: prod,
			StatusCode:   http.StatusOK,
			Features:     feats,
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
		outReq.Header.Set(hdrRouteID, route.routeID)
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

// TestHostMatrixCheckNegativeControls verifies that:
//  1. A truncated workload (missing sends) fails reconciliation under EnforceExactCounts: true.
//  2. An explicit window cell whose observed sends all stay below cfg.MaxLiveBudgetTokens
//     fails verifyExplicitCellExceededAutoCap.
func TestHostMatrixCheckNegativeControls(t *testing.T) {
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

// TestAllRegisteredProducersAndLocalBoundaries exercises every registered
// SessionProducerKind through real ScreenOutbound + real adapter capture, and
// verifies the local `summarize` and `nativegen` boundaries emit zero external
// provider sends while preserving recall pointers and fail-closed budget rules.
func TestAllRegisteredProducersAndLocalBoundaries(t *testing.T) {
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
	oaiProf := promptcachesim.ResolveProfile(oaiPolicy, promptcachesim.GrammarOpenAIChat, "gpt-5.4", promptcachesim.WithResidency(openAIResidency()))

	t.Run("all registered SessionProducerKinds traverse real ScreenOutbound and adapter capture", func(t *testing.T) {
		clk := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 13, 0, 0, 0, time.UTC))
		sim := promptcachesim.NewSimulator(clk)
		counter := promptcachesim.NewFixtureCounter("fixture-all-producers", func(s string) int { return max(1, len(s)/4) })
		route := matrixRouteSpec{name: "automatic_prefix", routeID: "fixture-all-producers-route", routePath: "/chat/completions", modelID: "gpt-5.4", isClaude: false}
		loop := newMatrixLoopbackCapture(t, sim, clk, counter, claudeProf, oaiProf, route.routeID, route.modelID)
		kinds := discoverSessionProducerKinds(t)
		if len(kinds) == 0 {
			t.Fatal("no registered SessionProducerKinds")
		}

		seen := make(map[modelcall.SessionProducerKind]bool, len(kinds))
		for idx, kind := range kinds {
			spec, ok := modelcall.LookupSessionProducer(kind)
			if !ok {
				t.Fatalf("LookupSessionProducer(%q) returned false", kind)
			}
			resolved := spec.ResolveBudget(modelcall.ProducerBudgetInput{
				RouteWindow:   131072,
				OutputReserve: 1024,
				Headroom:      1024,
			})
			if resolved.EffectiveInputCap <= 0 {
				t.Fatalf("ResolveBudget(%q) invalid: budget=%+v", kind, resolved)
			}

			req := modelcall.CompletionRequest{
				Model: route.modelID,
				Debug: modelcall.RequestDebug{
					SessionID:    "fixture-all-producers",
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
		counter := promptcachesim.NewFixtureCounter("fixture-local-summarize", func(s string) int { return max(1, len(s)/4) })
		loop := newMatrixLoopbackCapture(t, sim, clk, counter, claudeProf, oaiProf, "fixture-local-none", "")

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
		counter := promptcachesim.NewFixtureCounter("fixture-local-nativegen", func(s string) int { return max(1, len(s)/4) })
		loop := newMatrixLoopbackCapture(t, sim, clk, counter, claudeProf, oaiProf, "fixture-local-none", "")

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
				SessionID:    "fixture-nativegen-boundary",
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
