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
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/promptcachesim"
	"github.com/lycaon/lycaon/test/wiring"
)

// re04ScreenedLoopbackClient routes real RE04 ServeApp model requests through
// the host's real Registry.ScreenOutbound boundary and dispatches each request
// over an isolated per-request loopback forwarder carrying correlation headers
// without modifying paid JSON bytes or sharing mutable state across concurrent
// calls.
type re04ScreenedLoopbackClient struct {
	loopbackURL string
	policy      providerprofile.PromptCachePolicy
	registryFn  func() *llm.Registry
	seq         atomic.Int64
}

func resolveProductionProducerKind(ctx context.Context, req modelcall.CompletionRequest) (modelcall.SessionProducerKind, error) {
	if req.Debug.ProducerKind != "" {
		return req.Debug.ProducerKind, nil
	}
	if kind := modelcall.SessionProducerKindFromContext(ctx); kind != "" {
		return kind, nil
	}
	if kind := modelcall.SessionProducerKindForPurpose(req.Debug.Purpose); kind != "" {
		return kind, nil
	}
	if strings.EqualFold(strings.TrimSpace(req.Debug.AgentType), "coordinator") {
		return modelcall.ProducerCoordinator, nil
	}
	if strings.EqualFold(strings.TrimSpace(req.Debug.AgentType), "worker") {
		return modelcall.ProducerWorker, nil
	}
	return "", fmt.Errorf("missing production SessionProducerKind (purpose=%q agent_type=%q)", req.Debug.Purpose, req.Debug.AgentType)
}

func (c *re04ScreenedLoopbackClient) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	reg := c.registryFn()
	if reg == nil {
		return nil, fmt.Errorf("fail-closed: RE04 llm.Registry unavailable")
	}
	screened, err := reg.ScreenOutbound(ctx, llm.ScreenDestination{ID: "anthropic", ProviderID: "anthropic"}, req)
	if err != nil {
		return nil, err
	}
	prodKind, err := resolveProductionProducerKind(ctx, screened)
	if err != nil {
		return nil, err
	}
	step := int(c.seq.Add(1))
	lid := strings.TrimSpace(screened.Debug.CallID)
	if lid == "" {
		lid = fmt.Sprintf("re04-call-%03d", step)
	}

	// Per-request loopback forwarder injects test-only correlation headers without
	// altering paid JSON bytes or sharing mutable state across concurrent workers.
	fwd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, rErr := io.ReadAll(r.Body)
		if rErr != nil {
			http.Error(w, rErr.Error(), http.StatusInternalServerError)
			return
		}
		outReq, nErr := http.NewRequestWithContext(r.Context(), r.Method, c.loopbackURL+r.URL.Path, strings.NewReader(string(body)))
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

	ap := anthropic.New("anthropic", fwd.URL, "fixture-key", "claude-sonnet-4-6", providerprofile.Anthropic()).WithPromptCache(c.policy)
	defer ap.CloseIdleConnections()

	thinkOff := false
	screened.Model = "claude-sonnet-4-6"
	screened.ThinkingOverride = &modelcall.ThinkingOverride{Enabled: &thinkOff}
	return ap.Complete(ctx, screened)
}

func (c *re04ScreenedLoopbackClient) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	comp, err := c.Complete(ctx, req)
	if err != nil {
		return nil, err
	}
	ch := make(chan modelcall.StreamChunk, 1)
	ch <- modelcall.StreamChunk{
		Content:   comp.Content,
		ToolCalls: comp.ToolCalls,
		Usage:     comp.Usage,
		Done:      true,
	}
	close(ch)
	return ch, nil
}

// TestPC03RE04HostSmokeAndNegativeControl boots the real RE04 ServeApp host via
// wiring.BuildForTest, drives a real Ask session with real `read` tool execution
// through the real outbound screen and real Anthropic wire adapter to a
// fail-closed loopback + promptcachesim endpoint, confirms real evidence
// retrieval and final answer in SQLite session state, reconciles observed
// physical attempts via ReconcileObservedAttempts, and verifies a real extra
// tool turn causes the exact expected extra physical send and count violation.
func TestPC03RE04HostSmokeAndNegativeControl(t *testing.T) {
	cfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "LoadConfigBudgetSnapshot", err)
	manifests, err := BuildAllowanceMatrix(cfg)
	testutil.FailErr(t, "BuildAllowanceMatrix", err)
	if len(manifests) != 24 {
		t.Fatalf("expected 24 workload/window cells, got %d", len(manifests))
	}

	runRE04Smoke := func(t *testing.T, extraToolCalls int) (attempts []ObservedWireAttempt, cacheReads int, sawRealReadResult, sawFinalAnswer bool) {
		t.Helper()
		t0 := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
		clk := promptcachesim.NewFakeClock(t0)
		sim := promptcachesim.NewSimulator(clk)
		counter := promptcachesim.NewFixtureCounter("pc03-re04-smoke", func(s string) int { return max(1, len(s)/4) })
		claudePolicy := providerprofile.PromptCachePolicy{
			Profile: "anthropic",
			Mode:    providerprofile.PromptCacheExplicitBreakpoints,
			Lifetime: providerprofile.PromptCacheLifetime{
				Standing: providerprofile.CacheDuration(time.Hour),
				History:  providerprofile.CacheDuration(5 * time.Minute),
			},
		}
		claudeProf := promptcachesim.ResolveProfile(claudePolicy, promptcachesim.GrammarAnthropicMessages, "claude-sonnet-4-6")

		var mu sync.Mutex
		callNum := 0

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			parsed, pErr := promptcachesim.ParseAnthropicRequest(raw, claudeProf, counter, promptcachesim.ParseOptions{})
			if pErr != nil {
				http.Error(w, pErr.Error(), http.StatusBadRequest)
				return
			}
			res, sErr := sim.Simulate(promptcachesim.SimRequest{
				Profile:   claudeProf,
				Namespace: promptcachesim.Namespace{RouteID: "anthropic", Model: parsed.Model},
				Counter:   counter,
				Parsed:    parsed,
			})
			if sErr != nil {
				http.Error(w, sErr.Error(), http.StatusInternalServerError)
				return
			}
			sum := sha256.Sum256(raw)
			lid := r.Header.Get(hdrLogicalID)
			prod := modelcall.SessionProducerKind(r.Header.Get(hdrProducer))
			stepIdx, _ := strconv.Atoi(r.Header.Get(hdrStepIndex))

			mu.Lock()
			callNum++
			n := callNum
			cacheReads += res.Billing.Read
			attempts = append(attempts, ObservedWireAttempt{
				TransportID:  lid,
				Route:        r.URL.Path,
				ProducerKind: prod,
				StepIndex:    stepIdx,
				BodyDigest:   hex.EncodeToString(sum[:8]),
				InputTokens:  res.Billing.TotalInput,
				StatusCode:   http.StatusOK,
			})
			mu.Unlock()
			clk.Advance(5 * time.Second)

			var content []map[string]any
			stopReason := "end_turn"
			if n <= 1+extraToolCalls {
				stopReason = "tool_use"
				content = []map[string]any{{
					"type":  "tool_use",
					"id":    fmt.Sprintf("toolu_re04_%d", n),
					"name":  "read",
					"input": map[string]any{"path": "module.go"},
				}}
			} else {
				content = []map[string]any{{
					"type": "text",
					"text": "Inspected module.go: exported symbol is ComputeCacheAnchor.",
				}}
			}
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          fmt.Sprintf("msg_re04_%d", n),
				"type":        "message",
				"role":        "assistant",
				"model":       "claude-sonnet-4-6",
				"content":     content,
				"stop_reason": stopReason,
				"usage": map[string]any{
					"input_tokens":                res.Billing.Uncached,
					"output_tokens":               24,
					"cache_read_input_tokens":     res.Billing.Read,
					"cache_creation_input_tokens": res.Billing.TotalWrites(),
				},
			})
		}))
		defer srv.Close()

		var h *wiring.Harness
		client := &re04ScreenedLoopbackClient{
			loopbackURL: srv.URL,
			policy:      claudePolicy,
			registryFn: func() *llm.Registry {
				if h == nil || h.Sessions == nil || h.Sessions.Manager == nil {
					return nil
				}
				return h.Sessions.Manager.Coordinator.Model.LLMService.Registry
			},
		}
		h = wiring.BuildForTest(t, wiring.WithLLMClient(client))

		workspaceDir := t.TempDir()
		testutil.FailErr(t, "write module.go", os.WriteFile(filepath.Join(workspaceDir, "module.go"), []byte("package sample\n\nfunc ComputeCacheAnchor() string { return \"anchor\" }\n"), 0o600))

		sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Mode: "ask"}, workspaceDir)
		testutil.FailErr(t, "create ask session", err)

		ctx, cancel := context.WithTimeout(h.OwnerCtx(t, context.Background()), 30*time.Second)
		defer cancel()
		_, err = h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "Inspect module.go and report its exported symbol.")
		testutil.FailErr(t, "submit prompt", err)

		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			msgs, lErr := h.Store.Transcript.ListMessages(ctx, sess.ID)
			testutil.FailErr(t, "list transcript", lErr)
			for _, m := range msgs {
				if m.Role == api.MessageRoleTool && m.ToolResult != nil && strings.Contains(m.ToolResult.Content, "ComputeCacheAnchor") {
					sawRealReadResult = true
				}
				if m.Role == api.MessageRoleAssistant && strings.Contains(m.Content, "ComputeCacheAnchor") {
					sawFinalAnswer = true
				}
			}
			if sawRealReadResult && sawFinalAnswer {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		mu.Lock()
		out := append([]ObservedWireAttempt(nil), attempts...)
		reads := cacheReads
		mu.Unlock()
		return out, reads, sawRealReadResult, sawFinalAnswer
	}

	// Focused 2-send RE04 smoke expectation (distinct from the full 40-call review cell).
	smokeManifest := AllowanceManifest{
		WorkloadID:   "re04_host_smoke",
		WindowCellID: "131k_auto",
		SendInventory: []ProducerOccurrenceAllowance{{
			Kind:                  modelcall.ProducerCoordinator,
			Purpose:               "turn",
			ExpectedAttempts:      2,
			ExpectedSends:         2,
			MaxInputTokensPerSend: 131072,
			BudgetSource:          "compaction.yaml",
		}},
	}

	// 1. Positive control: real RE04 host turn with real `read` tool execution, evidence, and final answer.
	posAttempts, posReads, sawRead, sawAnswer := runRE04Smoke(t, 0)
	if !sawRead || !sawAnswer {
		t.Fatalf("RE04 host smoke incomplete: sawRead=%v sawAnswer=%v attempts=%d", sawRead, sawAnswer, len(posAttempts))
	}
	if posReads == 0 {
		t.Fatal("RE04 host smoke expected warm prompt-cache read on post-tool turn")
	}
	posReport := ReconcileObservedAttempts(smokeManifest, posAttempts, ReconcileOptions{
		AllowedRoutes:      []string{"/messages"},
		EnforceExactCounts: true,
	})
	if len(posReport.Violations) > 0 {
		t.Fatalf("RE04 host smoke reconciliation failed: %v", posReport.Violations)
	}

	// 2. Negative control: extra real tool turn must cause 3 physical sends and an exact count violation!
	negAttempts, _, negRead, negAnswer := runRE04Smoke(t, 1)
	if !negRead || !negAnswer {
		t.Fatalf("RE04 negative control did not settle: sawRead=%v sawAnswer=%v", negRead, negAnswer)
	}
	if len(negAttempts) != 3 {
		t.Fatalf("negative control expected 3 physical sends (1 extra real tool turn), got %d", len(negAttempts))
	}
	negReport := ReconcileObservedAttempts(smokeManifest, negAttempts, ReconcileOptions{
		AllowedRoutes:      []string{"/messages"},
		EnforceExactCounts: true,
	})
	sawCountViolation := false
	for _, v := range negReport.Violations {
		if strings.Contains(v, "coordinator") && (strings.Contains(v, "3") || strings.Contains(v, "expected") || strings.Contains(v, "exceed")) {
			sawCountViolation = true
			break
		}
	}
	if !sawCountViolation {
		t.Fatalf("negative control expected coordinator count violation for 3 vs 2 sends, got %v", negReport.Violations)
	}
}
