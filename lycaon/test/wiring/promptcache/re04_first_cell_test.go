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
// the host's real Registry.ScreenOutbound boundary and then dispatches over the
// real Anthropic adapter to the fail-closed loopback simulator server.
type re04ScreenedLoopbackClient struct {
	provider   *anthropic.Provider
	registryFn func() *llm.Registry
	onDispatch func(logicalID string, kind modelcall.SessionProducerKind, step int)
	seq        atomic.Int64
}

func classifyProducerFromRequest(req modelcall.CompletionRequest) modelcall.SessionProducerKind {
	purpose := strings.ToLower(strings.TrimSpace(req.Debug.Purpose))
	switch {
	case strings.Contains(purpose, "compact") || strings.Contains(purpose, "summar"):
		return modelcall.ProducerCompaction
	case strings.Contains(purpose, "brief"):
		return modelcall.ProducerFileBriefing
	case strings.Contains(purpose, "refresh"):
		return modelcall.ProducerCacheRefresh
	case strings.EqualFold(strings.TrimSpace(req.Debug.AgentType), "worker"):
		return modelcall.ProducerWorker
	default:
		return modelcall.ProducerCoordinator
	}
}

func (c *re04ScreenedLoopbackClient) prepareAndScreen(ctx context.Context, req modelcall.CompletionRequest) (modelcall.CompletionRequest, error) {
	if c.registryFn != nil {
		if reg := c.registryFn(); reg != nil {
			var err error
			req, err = reg.ScreenOutbound(ctx, llm.ScreenDestination{ID: "anthropic", ProviderID: "anthropic"}, req)
			if err != nil {
				return req, err
			}
		}
	}
	step := int(c.seq.Add(1))
	lid := strings.TrimSpace(req.Debug.CallID)
	if lid == "" {
		lid = fmt.Sprintf("re04-call-%03d", step)
	}
	if c.onDispatch != nil {
		c.onDispatch(lid, classifyProducerFromRequest(req), step)
	}
	thinkOff := false
	req.Model = "claude-sonnet-4-6"
	req.ThinkingOverride = &modelcall.ThinkingOverride{Enabled: &thinkOff}
	return req, nil
}

func (c *re04ScreenedLoopbackClient) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	screened, err := c.prepareAndScreen(ctx, req)
	if err != nil {
		return nil, err
	}
	return c.provider.Complete(ctx, screened)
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

// TestPC03RE04FirstCellAndNegativeControl boots the real RE04 ServeApp host via
// wiring.BuildForTest, drives a real Ask session with real tool execution
// (`read` on a workspace file) through the real outbound screen and real
// Anthropic wire adapter to a fail-closed loopback + promptcachesim endpoint,
// retrieves the real evidence handle from SQLite session state, reconciles
// observed physical attempts via ReconcileObservedAttempts, and verifies a real
// negative control (an extra unbudgeted model send) fails reconciliation.
func TestPC03RE04FirstCellAndNegativeControl(t *testing.T) {
	cfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "LoadConfigBudgetSnapshot", err)
	manifests, err := BuildAllowanceMatrix(cfg)
	testutil.FailErr(t, "BuildAllowanceMatrix", err)
	if len(manifests) != 24 {
		t.Fatalf("expected 24 workload/window cells, got %d", len(manifests))
	}

	runRE04Session := func(t *testing.T, extraToolCalls int) (attempts []ObservedWireAttempt, cacheReads int, sawRealReadResult bool) {
		t.Helper()
		t0 := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
		clk := promptcachesim.NewFakeClock(t0)
		sim := promptcachesim.NewSimulator(clk)
		counter := promptcachesim.NewFixtureCounter("pc03-re04", func(s string) int { return max(1, len(s)/4) })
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
		var curLID string
		var curProd modelcall.SessionProducerKind
		var curStep int
		callNum := 0

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			parsed, err := promptcachesim.ParseAnthropicRequest(raw, claudeProf, counter, promptcachesim.ParseOptions{})
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			res := sim.Simulate(promptcachesim.SimRequest{
				Profile:   claudeProf,
				Namespace: promptcachesim.Namespace{RouteID: "anthropic", Model: "claude-sonnet-4-6"},
				Parsed:    parsed,
			})
			sum := sha256.Sum256(raw)
			mu.Lock()
			callNum++
			n := callNum
			cacheReads += res.Billing.Read
			attempts = append(attempts, ObservedWireAttempt{
				TransportID:  curLID,
				Route:        r.URL.Path,
				ProducerKind: curProd,
				StepIndex:    curStep,
				BodyDigest:   hex.EncodeToString(sum[:8]),
				InputTokens:  res.Billing.TotalInput,
				StatusCode:   http.StatusOK,
			})
			mu.Unlock()
			clk.Advance(5 * time.Second)

			// Scripted responder: first (1 + extraToolCalls) calls invoke real `read` on module.go,
			// then final call answers citing the real symbol from module.go.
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

		ap := anthropic.New("anthropic", srv.URL, "fixture-key", "claude-sonnet-4-6", providerprofile.Anthropic()).WithPromptCache(claudePolicy)
		t.Cleanup(ap.CloseIdleConnections)

		var h *wiring.Harness
		client := &re04ScreenedLoopbackClient{
			provider: ap,
			registryFn: func() *llm.Registry {
				if h == nil || h.Sessions == nil || h.Sessions.Manager == nil {
					return nil
				}
				return h.Sessions.Manager.Coordinator.Model.LLMService.Registry
			},
			onDispatch: func(lid string, kind modelcall.SessionProducerKind, step int) {
				mu.Lock()
				curLID, curProd, curStep = lid, kind, step
				mu.Unlock()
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

		// Wait for real RE04 session turn to settle in SQLite transcript.
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			msgs, lErr := h.Store.Transcript.ListMessages(ctx, sess.ID)
			testutil.FailErr(t, "list transcript", lErr)
			hasAnswer := false
			for _, m := range msgs {
				if m.Role == api.MessageRoleTool && m.ToolResult != nil && strings.Contains(m.ToolResult.Content, "ComputeCacheAnchor") {
					sawRealReadResult = true
				}
				if m.Role == api.MessageRoleAssistant && strings.Contains(m.Content, "ComputeCacheAnchor") {
					hasAnswer = true
				}
			}
			if sawRealReadResult && hasAnswer {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		mu.Lock()
		out := append([]ObservedWireAttempt(nil), attempts...)
		reads := cacheReads
		mu.Unlock()
		return out, reads, sawRealReadResult
	}

	// Build a focused single-turn review cell expectation (2 coordinator sends: read + answer).
	cellManifest := AllowanceManifest{
		WorkloadID:   "re04_first_cell",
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

	// 1. Positive control: real RE04 host turn with real `read` tool execution & evidence retrieval.
	posAttempts, posReads, sawRead := runRE04Session(t, 0)
	if !sawRead {
		t.Fatal("RE04 first cell did not persist/retrieve real `read` evidence for module.go")
	}
	if posReads == 0 {
		t.Fatal("RE04 first cell expected warm prompt-cache read on post-tool turn")
	}
	posReport := ReconcileObservedAttempts(cellManifest, posAttempts, ReconcileOptions{
		AllowedRoutes:      []string{"/messages"},
		EnforceExactCounts: true,
	})
	if len(posReport.Violations) > 0 {
		t.Fatalf("RE04 first cell reconciliation failed: %v", posReport.Violations)
	}

	// 2. Negative control: real RE04 host turn triggering an extra unbudgeted send MUST fail reconciliation!
	negAttempts, _, _ := runRE04Session(t, 1)
	negReport := ReconcileObservedAttempts(cellManifest, negAttempts, ReconcileOptions{
		AllowedRoutes:      []string{"/messages"},
		EnforceExactCounts: true,
	})
	if len(negReport.Violations) == 0 {
		t.Fatalf("negative control with real extra unbudgeted send must fail reconciliation, got %+v", negReport)
	}
}
