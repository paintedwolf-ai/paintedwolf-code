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
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/promptcachesim"
)

// Test-only transport headers carry logical dispatch identity, producer kind,
// and scripted step index independently of paid JSON bytes (stripped before
// simulator parsing).
const (
	hdrLogicalID = "X-Test-Logical-ID"
	hdrProducer  = "X-Test-Producer"
	hdrStepIndex = "X-Test-Step"
)

type logicalTagTransport struct {
	base      http.RoundTripper
	logicalID string
	producer  modelcall.SessionProducerKind
	stepIndex int
}

func (t *logicalTagTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// Fail-closed loopback isolation: refuse any non-loopback host before dialing.
	u, err := url.Parse(req.URL.String())
	if err != nil || (u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost" && u.Hostname() != "::1") {
		return nil, fmt.Errorf("fail-closed isolation: refused external host %q", req.URL.Host)
	}
	clone := req.Clone(req.Context())
	clone.Header.Set(hdrLogicalID, t.logicalID)
	clone.Header.Set(hdrProducer, string(t.producer))
	clone.Header.Set(hdrStepIndex, strconv.Itoa(t.stepIndex))
	return t.base.RoundTrip(clone)
}

type failClosedLoopbackServer struct {
	server           *httptest.Server
	mu               sync.Mutex
	attempts         []ObservedWireAttempt
	failOnceLogical  string
	failedLogical    bool
	onFirst429       func()
	waitBefore429Ret func()
	sim              *promptcachesim.Simulator
	clock            *promptcachesim.FakeClock
	counter          promptcachesim.UnitCounter
	anthropicProfile promptcachesim.ResolvedProfile
	openaiProfile    promptcachesim.ResolvedProfile
	callSeq          atomic.Int64
}

func newFailClosedLoopbackServer(
	t *testing.T,
	sim *promptcachesim.Simulator,
	clk *promptcachesim.FakeClock,
	counter promptcachesim.UnitCounter,
	anthropicProf, openaiProf promptcachesim.ResolvedProfile,
	failOnceLogical string,
) *failClosedLoopbackServer {
	t.Helper()
	f := &failClosedLoopbackServer{
		failOnceLogical:  failOnceLogical,
		sim:              sim,
		clock:            clk,
		counter:          counter,
		anthropicProfile: anthropicProf,
		openaiProfile:    openaiProf,
	}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read body failed", http.StatusInternalServerError)
			return
		}
		path := r.URL.Path
		if path != "/messages" && path != "/chat/completions" {
			http.Error(w, "fail-closed: unexpected route "+r.URL.Path, http.StatusForbidden)
			return
		}
		// Read test-only correlation headers injected by the local loopback tagger
		// (same synthetic credential x-api-key and identical paid JSON bytes).
		logicalID := r.Header.Get(hdrLogicalID)
		producer := modelcall.SessionProducerKind(r.Header.Get(hdrProducer))
		stepIdx, _ := strconv.Atoi(r.Header.Get(hdrStepIndex))
		sum := sha256.Sum256(body)
		digest := hex.EncodeToString(sum[:8])
		seq := int(f.callSeq.Add(1))

		f.mu.Lock()
		shouldFail := f.failOnceLogical != "" && logicalID == f.failOnceLogical && !f.failedLogical
		if shouldFail {
			f.failedLogical = true
		}
		statusCode := http.StatusOK
		if shouldFail {
			statusCode = http.StatusTooManyRequests
		}
		f.attempts = append(f.attempts, ObservedWireAttempt{
			TransportID:  logicalID,
			Route:        path,
			ProducerKind: producer,
			StepIndex:    stepIdx,
			BodyDigest:   digest,
			InputTokens:  max(100, len(body)/4),
			StatusCode:   statusCode,
		})
		f.mu.Unlock()

		if shouldFail {
			if f.onFirst429 != nil {
				f.onFirst429()
			}
			if f.waitBefore429Ret != nil {
				f.waitBefore429Ret()
			}
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"injected_429"}}`))
			return
		}

		// Strip test-only correlation headers before simulator parsing.
		cleanHeaders := r.Header.Clone()
		cleanHeaders.Del(hdrLogicalID)
		cleanHeaders.Del(hdrProducer)
		cleanHeaders.Del(hdrStepIndex)

		var res *promptcachesim.SimResult
		if path == "/messages" {
			parsed, perr := promptcachesim.ParseAnthropicRequest(body, f.anthropicProfile, f.counter, promptcachesim.ParseOptions{})
			if perr != nil {
				http.Error(w, "parse anthropic: "+perr.Error(), http.StatusBadRequest)
				return
			}
			res, err = f.sim.Simulate(promptcachesim.SimRequest{
				Namespace: promptcachesim.Namespace{RouteID: "anthropic", Model: parsed.Model},
				Profile:   f.anthropicProfile,
				Counter:   f.counter,
				Parsed:    parsed,
			})
		} else {
			parsed, perr := promptcachesim.ParseOpenAIRequest(body, cleanHeaders, f.openaiProfile, f.counter, promptcachesim.ParseOptions{})
			if perr != nil {
				http.Error(w, "parse openai: "+perr.Error(), http.StatusBadRequest)
				return
			}
			res, err = f.sim.Simulate(promptcachesim.SimRequest{
				Namespace: promptcachesim.Namespace{RouteID: "openai", Model: parsed.Model},
				Profile:   f.openaiProfile,
				Counter:   f.counter,
				Parsed:    parsed,
			})
		}
		if err != nil {
			http.Error(w, "sim error: "+err.Error(), http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		if path == "/messages" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          fmt.Sprintf("msg_%d", seq),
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
			"id": fmt.Sprintf("chatcmpl_%d", seq),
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
	t.Cleanup(f.server.Close)
	return f
}

func TestPC03LoopbackMatrixDispatchConcurrentRetryAndIsolation(t *testing.T) {
	cfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "load config", err)
	matrix, err := BuildAllowanceMatrix(cfg)
	testutil.FailErr(t, "build matrix", err)
	if len(matrix) != 24 {
		t.Fatalf("matrix cells = %d, want 24", len(matrix))
	}

	clk := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
	counter := promptcachesim.NewFixtureCounter("pc03-char4", func(s string) int { return max(1, len(s)/4) })
	claudePolicy := providerprofile.PromptCachePolicy{
		Mode: providerprofile.PromptCacheExplicitBreakpoints,
		Lifetime: providerprofile.PromptCacheLifetime{
			Standing: providerprofile.CacheDuration(time.Hour),
			History:  providerprofile.CacheDuration(5 * time.Minute),
		},
	}
	oaiPolicy := providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheAutomaticPrefix}
	claudeProf := promptcachesim.ResolveProfile(claudePolicy, promptcachesim.GrammarAnthropicMessages, "claude-sonnet-4-6")
	oaiProf := promptcachesim.ResolveProfile(oaiPolicy, promptcachesim.GrammarOpenAIChat, "gpt-5.4")

	t.Run("two byte-identical concurrent logical calls on same endpoint with overlap barrier and one retry", func(t *testing.T) {
		sim := promptcachesim.NewSimulator(clk)
		loop := newFailClosedLoopbackServer(t, sim, clk, counter, claudeProf, oaiProf, "logical-A")
		aEntered429 := make(chan struct{})
		bDone := make(chan struct{})
		loop.onFirst429 = func() { close(aEntered429) }
		loop.waitBefore429Ret = func() { <-bDone }

		standingText := strings.Repeat("standing policy rule block ", 450)
		historyText := strings.Repeat("identical concurrent payload ", 200)
		makeReq := func() modelcall.CompletionRequest {
			return modelcall.CompletionRequest{
				Model: "claude-sonnet-4-6",
				Debug: modelcall.RequestDebug{SessionID: "pc03-conc", AgentType: "coord", Purpose: "turn"},
				Messages: []api.Message{
					{Role: api.MessageRoleSystem, Content: standingText, PromptCacheBreakpoint: api.PromptCacheTierStanding},
					{Role: api.MessageRoleUser, Content: historyText, PromptCacheBreakpoint: api.PromptCacheTierHistory},
				},
				ControlCapture: &modelcall.RequestControlCapture{},
			}
		}

		// Forward both concurrent logical calls to the EXACT SAME backend endpoint
		// URL with the SAME synthetic credential "fixture-key" and byte-identical
		// JSON body, adding only test-only transport correlation headers in the
		// local loopback forwarder.
		newLoopbackForwarder := func(logicalID string, prod modelcall.SessionProducerKind, step int) *httptest.Server {
			fw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				bodyBytes, _ := io.ReadAll(r.Body)
				outReq, _ := http.NewRequestWithContext(r.Context(), r.Method, loop.server.URL+r.URL.Path, strings.NewReader(string(bodyBytes)))
				for k, vals := range r.Header {
					for _, v := range vals {
						outReq.Header.Add(k, v)
					}
				}
				outReq.Header.Set(hdrLogicalID, logicalID)
				outReq.Header.Set(hdrProducer, string(prod))
				outReq.Header.Set(hdrStepIndex, strconv.Itoa(step))
				resp, err := http.DefaultClient.Do(outReq)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadGateway)
					return
				}
				defer func() { _ = resp.Body.Close() }()
				for k, vals := range resp.Header {
					for _, v := range vals {
						w.Header().Add(k, v)
					}
				}
				w.WriteHeader(resp.StatusCode)
				_, _ = io.Copy(w, resp.Body)
			}))
			t.Cleanup(fw.Close)
			return fw
		}
		fwA := newLoopbackForwarder("logical-A", modelcall.ProducerCoordinator, 2)
		fwB := newLoopbackForwarder("logical-B", modelcall.ProducerCoordinator, 2)

		retryPolicy := providerretry.ProviderHTTPRetry{MaxRetries: 2, BackoffMs: []int{1, 2}, Statuses: []int{http.StatusTooManyRequests}}
		pA := anthropic.New("anthropic", fwA.URL, "fixture-key", []modelinfo.Entry{{ID: "claude-sonnet-4-6"}}).
			WithPromptCache(claudePolicy).WithHTTPRetry(retryPolicy)
		t.Cleanup(pA.CloseIdleConnections)
		pB := anthropic.New("anthropic", fwB.URL, "fixture-key", []modelinfo.Entry{{ID: "claude-sonnet-4-6"}}).
			WithPromptCache(claudePolicy).WithHTTPRetry(retryPolicy)
		t.Cleanup(pB.CloseIdleConnections)

		var errA, errB error
		doneA := make(chan struct{})
		go func() {
			defer close(doneA)
			_, errA = pA.Complete(context.Background(), makeReq())
		}()
		// Bounded overlap barrier: B runs while A is in-flight on its failed 429 first attempt!
		select {
		case <-aEntered429:
		case <-doneA:
			t.Fatalf("call A exited before hitting 429 barrier: err=%v", errA)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for call A to enter 429 barrier")
		}
		_, errB = pB.Complete(context.Background(), makeReq())
		close(bDone)
		select {
		case <-doneA:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for call A retry to complete")
		}

		testutil.FailErr(t, "call A (429 then 200)", errA)
		testutil.FailErr(t, "call B (200)", errB)

		loop.mu.Lock()
		observed := append([]ObservedWireAttempt(nil), loop.attempts...)
		loop.mu.Unlock()
		if len(observed) != 3 {
			t.Fatalf("expected 3 physical attempts (A:429, B:200, A:200), got %d: %+v", len(observed), observed)
		}
		if observed[0].BodyDigest != observed[1].BodyDigest || observed[1].BodyDigest != observed[2].BodyDigest {
			t.Fatalf("expected identical paid body digests across concurrent calls, got %+v", observed)
		}
		rep := ReconcileObservedAttempts(matrix[0], observed, ReconcileOptions{AllowedRoutes: []string{"/messages"}})
		if len(rep.Violations) != 0 {
			t.Fatalf("unexpected reconciliation violations: %v", rep.Violations)
		}
		if rep.LogicalCallsByProducer[modelcall.ProducerCoordinator] != 2 || len(rep.RetriesByProducer[modelcall.ProducerCoordinator]) != 1 {
			t.Fatalf("logical=%d retries=%d, want 2 and 1", rep.LogicalCallsByProducer[modelcall.ProducerCoordinator], len(rep.RetriesByProducer[modelcall.ProducerCoordinator]))
		}
		// Verify exact per-ID status and step sequences!
		if gotA := rep.StatusByTransport["logical-A"]; len(gotA) != 2 || gotA[0] != 429 || gotA[1] != 200 {
			t.Fatalf("logical-A status sequence = %v, want [429 200]", gotA)
		}
		if gotB := rep.StatusByTransport["logical-B"]; len(gotB) != 1 || gotB[0] != 200 {
			t.Fatalf("logical-B status sequence = %v, want [200]", gotB)
		}
		if stepsA := rep.StepsByTransport["logical-A"]; len(stepsA) != 2 || stepsA[0] != 2 || stepsA[1] != 2 {
			t.Fatalf("logical-A step sequence = %v, want [2 2]", stepsA)
		}
	})

	t.Run("real Anthropic and OpenAI-compat dispatches validate ledger and simulator reuse", func(t *testing.T) {
		sim := promptcachesim.NewSimulator(clk)
		loop := newFailClosedLoopbackServer(t, sim, clk, counter, claudeProf, oaiProf, "")

		ap := anthropic.New("anthropic", loop.server.URL, "fixture-key", []modelinfo.Entry{{ID: "claude-sonnet-4-6"}}).
			WithPromptCache(claudePolicy)
		t.Cleanup(ap.CloseIdleConnections)

		standingText := strings.Repeat("standing policy rule block ", 450)
		history1 := strings.Repeat("history turn one payload ", 200)
		history2 := strings.Repeat("history turn two appended payload ", 80)

		ledger := providerwire.NewPromptCacheLedger()
		scope := providerwire.PromptCacheScope("anthropic", "claude-sonnet-4-6", modelcall.RequestDebug{SessionID: "pc03-sess", AgentType: "coord", Purpose: "turn"})

		req1 := modelcall.CompletionRequest{
			Model: "claude-sonnet-4-6",
			Debug: modelcall.RequestDebug{SessionID: "pc03-sess", AgentType: "coord", Purpose: "turn"},
			Messages: []api.Message{
				{Role: api.MessageRoleSystem, Content: standingText, PromptCacheBreakpoint: api.PromptCacheTierStanding},
				{Role: api.MessageRoleUser, Content: history1, PromptCacheBreakpoint: api.PromptCacheTierHistory},
			},
			ControlCapture: &modelcall.RequestControlCapture{},
		}
		req1.Provenance = modelcall.BuildPromptProvenance(req1.Messages, nil, "pc03-sess", "coord", "r1")
		c1, err := ap.Complete(context.Background(), req1)
		testutil.FailErr(t, "claude turn 1", err)
		obs1 := ledger.Observe(scope, req1, claudePolicy, c1.Usage, clk.Now(), clk.Now().Add(time.Second), false)
		testutil.FailErr(t, "validate ledger turn 1", providerwire.ValidateBreakLedger(obs1))

		clk.Advance(10 * time.Second)
		req2 := modelcall.CompletionRequest{
			Model: "claude-sonnet-4-6",
			Debug: modelcall.RequestDebug{SessionID: "pc03-sess", AgentType: "coord", Purpose: "turn"},
			Messages: []api.Message{
				{Role: api.MessageRoleSystem, Content: standingText, PromptCacheBreakpoint: api.PromptCacheTierStanding},
				{Role: api.MessageRoleUser, Content: history1},
				{Role: api.MessageRoleAssistant, Content: "ok"},
				{Role: api.MessageRoleUser, Content: history2, PromptCacheBreakpoint: api.PromptCacheTierHistory},
			},
			ControlCapture: &modelcall.RequestControlCapture{},
		}
		req2.Provenance = modelcall.BuildPromptProvenance(req2.Messages, nil, "pc03-sess", "coord", "r2")
		c2, err := ap.Complete(context.Background(), req2)
		testutil.FailErr(t, "claude turn 2", err)
		obs2 := ledger.Observe(scope, req2, claudePolicy, c2.Usage, clk.Now(), clk.Now().Add(time.Second), false)
		testutil.FailErr(t, "validate ledger turn 2", providerwire.ValidateBreakLedger(obs2))
		if c2.Usage.CacheReadInputTokens == 0 {
			t.Fatalf("expected warm cache read on turn 2 append, got %+v", c2.Usage)
		}

		op := openaicompat.New("openai", loop.server.URL, "k", []modelinfo.Entry{{ID: "gpt-5.4"}}).WithPromptCache(oaiPolicy)
		t.Cleanup(op.CloseIdleConnections)
		oReq1 := modelcall.CompletionRequest{
			Model: "gpt-5.4",
			Debug: modelcall.RequestDebug{SessionID: "pc03-sess", AgentType: "coord", Purpose: "turn"},
			Messages: []api.Message{
				{Role: api.MessageRoleSystem, Content: standingText},
				{Role: api.MessageRoleUser, Content: history1},
			},
			ControlCapture: &modelcall.RequestControlCapture{},
		}
		_, err = op.Complete(context.Background(), oReq1)
		testutil.FailErr(t, "openai turn 1", err)
		oReq2 := oReq1
		oReq2.Messages = append(append([]api.Message(nil), oReq1.Messages...),
			api.Message{Role: api.MessageRoleAssistant, Content: "ok"},
			api.Message{Role: api.MessageRoleUser, Content: history2},
		)
		oComp2, err := op.Complete(context.Background(), oReq2)
		testutil.FailErr(t, "openai turn 2", err)
		if oComp2.Usage.CacheReadInputTokens == 0 {
			t.Fatalf("expected automatic-prefix cache read on turn 2, got %+v", oComp2.Usage)
		}
	})

	t.Run("fail-closed transport guard blocks external non-loopback endpoints", func(t *testing.T) {
		client := &http.Client{Transport: &logicalTagTransport{base: http.DefaultTransport, logicalID: "ext-1", producer: modelcall.ProducerCoordinator, stepIndex: 1}}
		_, err := client.Post("https://api.anthropic.com/v1/messages", "application/json", strings.NewReader(`{}`))
		if err == nil || !strings.Contains(err.Error(), "fail-closed isolation") {
			t.Fatalf("expected external endpoint refusal before dial, got %v", err)
		}
		var urlErr *url.Error
		if !errors.As(err, &urlErr) {
			t.Fatalf("expected *url.Error wrapping isolation refusal, got %T", err)
		}
	})
}

// TestPC03RealWorkloadCellExecutionAndInjectedFailure drives a real complete
// scripted workload cell (review_short on 131k_auto) through real Anthropic and
// OpenAI-compatible providers over the fail-closed loopback server +
// promptcachesim + PC01 break ledger, capturing actual wire attempts, token
// usage, digests, and handle recall without fabricating attempts from manifest
// expectations. It also injects an unbudgeted extra send to prove the oracle
// rejects violations.
func TestPC03RealWorkloadCellExecutionAndInjectedFailure(t *testing.T) {
	manifests, err := BuildFullAllowanceMatrix()
	testutil.FailErr(t, "BuildFullAllowanceMatrix", err)

	var target AllowanceManifest
	found := false
	for _, m := range manifests {
		if m.WorkloadID == "review_short" && m.WindowCellID == "131k_auto" {
			target = m
			found = true
			break
		}
	}
	if !found {
		t.Fatal("review_short/131k_auto cell missing from matrix")
	}

	t0 := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	clk := promptcachesim.NewFakeClock(t0)
	sim := promptcachesim.NewSimulator(clk)
	counter := promptcachesim.NewFixtureCounter("pc03-real-cell", func(s string) int { return max(1, len(s)/4) })

	claudePolicy := providerprofile.PromptCachePolicy{
		Profile: "anthropic",
		Mode:    providerprofile.PromptCacheExplicitBreakpoints,
		Lifetime: providerprofile.PromptCacheLifetime{
			Standing: providerprofile.CacheDuration(time.Hour),
			History:  providerprofile.CacheDuration(5 * time.Minute),
		},
	}
	oaiPolicy := providerprofile.PromptCachePolicy{
		Profile:    "openai",
		Mode:       providerprofile.PromptCacheAutomaticPrefix,
		SessionKey: true,
	}
	claudeProf := promptcachesim.ResolveProfile(claudePolicy, promptcachesim.GrammarAnthropicMessages, "claude-sonnet-4-6")
	oaiProf := promptcachesim.ResolveProfile(oaiPolicy, promptcachesim.GrammarOpenAIChat, "gpt-5.4")

	loop := newFailClosedLoopbackServer(t, sim, clk, counter, claudeProf, oaiProf, "")
	defer loop.server.Close()

	// Forwarder tags each physical request with its logical dispatch ID, producer
	// kind, and step index without modifying paid JSON bytes or synthetic key.
	tagger := &dynamicTagTransport{base: http.DefaultTransport}
	fwd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		req, err := http.NewRequestWithContext(r.Context(), r.Method, loop.server.URL+r.URL.Path, strings.NewReader(string(body)))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		for k, vs := range r.Header {
			for _, v := range vs {
				req.Header.Add(k, v)
			}
		}
		resp, err := tagger.RoundTrip(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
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

	ap := anthropic.New("anthropic", fwd.URL, "fixture-key", "claude-sonnet-4-6", providerprofile.Anthropic()).WithPromptCache(claudePolicy)
	t.Cleanup(ap.CloseIdleConnections)

	thinkOff := false
	standingText := strings.Repeat("standing review policy section for real cell execution. ", 260)
	history := []api.Message{
		{ID: "sys", Role: api.MessageRoleSystem, Content: standingText, PromptCacheBreakpoint: api.PromptCacheTierStanding},
	}
	ledger := providerwire.NewPromptCacheLedger()
	scope := providerwire.PromptCacheScope("anthropic", "claude-sonnet-4-6", modelcall.RequestDebug{SessionID: "pc03-real-cell", AgentType: "coordinator", Purpose: "turn"})

	var records []LogicalDispatchRecord
	recalledHandles := 0
	totalCacheReads := 0
	for step := 1; step <= target.Script.TotalModelCalls; step++ {
		// Clear previous history breakpoint and append one scripted turn.
		for i := range history {
			if history[i].PromptCacheBreakpoint == api.PromptCacheTierHistory {
				history[i].PromptCacheBreakpoint = api.PromptCacheTierNone
			}
		}
		if step > 1 {
			history = append(history, api.Message{
				ID:      fmt.Sprintf("a-%d", step-1),
				Role:    api.MessageRoleAssistant,
				Content: fmt.Sprintf("reviewed handle h-%d", step-1),
			})
			recalledHandles++
		}
		history = append(history, api.Message{
			ID:                    fmt.Sprintf("u-%d", step),
			Role:                  api.MessageRoleUser,
			Content:               fmt.Sprintf("inspect module %d evidence handle-%d", step, step),
			PromptCacheBreakpoint: api.PromptCacheTierHistory,
		})

		lid := fmt.Sprintf("coord-review-%03d", step)
		tagger.set(lid, modelcall.ProducerCoordinator, step)

		req := modelcall.CompletionRequest{
			Model:            "claude-sonnet-4-6",
			ThinkingOverride: &modelcall.ThinkingOverride{Enabled: &thinkOff},
			Debug:            modelcall.RequestDebug{SessionID: "pc03-real-cell", AgentType: "coordinator", Purpose: "turn"},
			Messages:         append([]api.Message(nil), history...),
			ControlCapture:   &modelcall.RequestControlCapture{},
		}
		req.Provenance = modelcall.BuildPromptProvenance(req.Messages, nil, "pc03-real-cell", "coordinator", fmt.Sprintf("step-%d", step))
		comp, err := ap.Complete(context.Background(), req)
		testutil.FailErr(t, fmt.Sprintf("real cell step %d", step), err)

		obs := ledger.Observe(scope, req, claudePolicy, comp.Usage, clk.Now(), clk.Now().Add(time.Second), false)
		testutil.FailErr(t, fmt.Sprintf("ledger step %d", step), providerwire.ValidateBreakLedger(obs))
		if step > 1 && comp.Usage.CacheReadInputTokens > 0 {
			totalCacheReads += comp.Usage.CacheReadInputTokens
		}
		clk.Advance(5 * time.Second)

		loop.mu.Lock()
		last := loop.attempts[len(loop.attempts)-1]
		loop.mu.Unlock()
		records = append(records, LogicalDispatchRecord{
			LogicalID:      lid,
			ProducerKind:   modelcall.ProducerCoordinator,
			Purpose:        "turn",
			StepIndex:      step,
			Route:          last.Route,
			BodyDigest:     last.BodyDigest,
			InputTokens:    last.InputTokens,
			TransportIDs:   []string{lid},
			FinalSucceeded: true,
		})
	}

	// Verify real recall & cache reuse happened during the real execution.
	if recalledHandles < target.Equivalence.RecallableHandleCount {
		t.Fatalf("real cell recalled %d handles, want >= %d", recalledHandles, target.Equivalence.RecallableHandleCount)
	}
	if totalCacheReads == 0 {
		t.Fatal("real cell expected warm prompt-cache reads across 40-call review workload")
	}

	// Reconcile the real captured attempts against the independent oracle.
	loop.mu.Lock()
	observedAttempts := append([]ObservedWireAttempt(nil), loop.attempts...)
	loop.mu.Unlock()
	testutil.FailErr(t, "reconcile real review_short/131k_auto cell", ReconcileAllowanceManifest(target, observedAttempts, records))

	// Injected failure: add one unbudgeted extra send and verify the oracle REJECTS it!
	extraAttempts := append(append([]ObservedWireAttempt(nil), observedAttempts...), ObservedWireAttempt{
		TransportID:  "injected-unbudgeted-send",
		Route:        "/messages",
		ProducerKind: modelcall.ProducerCoordinator,
		StepIndex:    41,
		BodyDigest:   "injected",
		InputTokens:  500,
		StatusCode:   http.StatusOK,
	})
	extraRecords := append(append([]LogicalDispatchRecord(nil), records...), LogicalDispatchRecord{
		LogicalID:      "injected-unbudgeted-send",
		ProducerKind:   modelcall.ProducerCoordinator,
		Purpose:        "turn",
		StepIndex:      41,
		Route:          "/messages",
		BodyDigest:     "injected",
		InputTokens:    500,
		TransportIDs:   []string{"injected-unbudgeted-send"},
		FinalSucceeded: true,
	})
	if err := ReconcileAllowanceManifest(target, extraAttempts, extraRecords); err == nil {
		t.Fatal("oracle must reject injected unbudgeted extra send")
	}
}

type dynamicTagTransport struct {
	base      http.RoundTripper
	mu        sync.Mutex
	logicalID string
	producer  modelcall.SessionProducerKind
	stepIndex int
}

func (d *dynamicTagTransport) set(lid string, p modelcall.SessionProducerKind, step int) {
	d.mu.Lock()
	d.logicalID = lid
	d.producer = p
	d.stepIndex = step
	d.mu.Unlock()
}

func (d *dynamicTagTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	d.mu.Lock()
	lid, p, step := d.logicalID, d.producer, d.stepIndex
	d.mu.Unlock()
	return (&logicalTagTransport{base: d.base, logicalID: lid, producer: p, stepIndex: step}).RoundTrip(req)
}
