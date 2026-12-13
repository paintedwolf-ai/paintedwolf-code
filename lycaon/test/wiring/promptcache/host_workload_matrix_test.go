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
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/promptcachesim"
	"github.com/lycaon/lycaon/test/wiring"
)

type openAIToolCallSpec struct {
	ID   string
	Name string
	Args map[string]any
}

func writeOpenAIMultiToolOrTextResponse(w http.ResponseWriter, id string, res *promptcachesim.SimResult, calls []openAIToolCallSpec, text string) {
	w.Header().Set("content-type", "application/json")
	msg := map[string]any{"role": "assistant"}
	finishReason := "stop"
	if len(calls) > 0 {
		wireCalls := make([]map[string]any, 0, len(calls))
		for _, c := range calls {
			rawArgs, _ := json.Marshal(c.Args)
			wireCalls = append(wireCalls, map[string]any{
				"id":   c.ID,
				"type": "function",
				"function": map[string]any{
					"name":      c.Name,
					"arguments": string(rawArgs),
				},
			})
		}
		msg["content"] = ""
		msg["tool_calls"] = wireCalls
		finishReason = "tool_calls"
	} else {
		msg["content"] = text
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id": id,
		"choices": []map[string]any{{
			"index":         0,
			"message":       msg,
			"finish_reason": finishReason,
		}},
		"usage": map[string]any{
			"prompt_tokens":     res.Bins.TotalInput,
			"completion_tokens": 24,
			"prompt_tokens_details": map[string]any{
				"cached_tokens": res.Bins.Read,
			},
		},
	})
}

func configureHostWindow(h *wiring.Harness, windowTokens int, windowSource string, maxIterations int) {
	compCfg := compaction.DefaultCompactionConfig()
	compCfg.WindowSource = windowSource
	compCfg.ModelContextWindow = windowTokens
	h.Sessions.Manager.Limits.SetMaxIterations(maxIterations)
	h.Sessions.Manager.Limits.SetModelSources(nil, nil)
	h.Sessions.Manager.Limits.SetFallback(staticCompactionSource{cfg: compCfg})
}

func waitForAssistantText(t *testing.T, ctx context.Context, h *wiring.Harness, sessID, substr string, timeout time.Duration) []api.Message {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		msgs, err := h.Store.Transcript.GetMessages(ctx, sessID)
		testutil.FailErr(t, "get transcript", err)
		for _, m := range msgs {
			if m.Role == api.MessageRoleAssistant && strings.Contains(m.Content, substr) {
				return msgs
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	msgs, _ := h.Store.Transcript.GetMessages(ctx, sessID)
	t.Fatalf("timed out waiting for assistant text %q in session %s (messages=%d)", substr, sessID, len(msgs))
	return nil
}

func hasNonRejectedRecallContaining(msgs []api.Message, substr string) bool {
	for _, m := range msgs {
		if m.Role == api.MessageRoleTool && m.ToolResult != nil &&
			m.ToolResult.Tool == "recall" &&
			m.ToolResult.Outcome != api.ToolResultOutcomeRejected &&
			strings.Contains(m.ToolResult.Content, substr) {
			return true
		}
	}
	return false
}

// TestPC03HostWorkloadImplementationLong300 executes the sustained 300-call
// implementation workload and the explicit 1M in-workload above-cap proof
// through real host wiring (wiring.BuildForTestAt + Submissions.Prompt +
// Registry.ScreenOutbound + real SQLite persistence + real read/recall tools +
// strict promptcachesim.Simulator).
func TestPC03HostWorkloadImplementationLong300(t *testing.T) {
	cfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "LoadConfigBudgetSnapshot", err)

	t.Run("implementation_long/131k_auto/300_calls_with_recall", func(t *testing.T) {
		const totalCalls = 300
		t0 := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
		clk := promptcachesim.NewFakeClock(t0)
		sim := promptcachesim.NewSimulator(clk)
		counter := promptcachesim.NewFixtureCounter("pc03-host-impl-300", func(s string) int { return max(1, len(s)/4) })
		oaiPolicy := providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheAutomaticPrefix}
		oaiProf := promptcachesim.ResolveProfile(oaiPolicy, promptcachesim.GrammarOpenAIChat, "gpt-5.4", promptcachesim.WithResidency(pc03OpenAIResidency()))

		var mu sync.Mutex
		coordCalls := 0
		totalCacheReads := 0
		var attempts []ObservedWireAttempt

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			res, sErr := simulateOpenAIWireStrict(sim, raw, r.Header, oaiProf, counter)
			if sErr != nil {
				http.Error(w, sErr.Error(), http.StatusBadRequest)
				return
			}
			sum := sha256.Sum256(raw)
			lid := r.Header.Get(hdrLogicalID)
			prod := modelcall.SessionProducerKind(r.Header.Get(hdrProducer))
			stepIdx, _ := strconv.Atoi(r.Header.Get(hdrStepIndex))

			mu.Lock()
			if prod == modelcall.ProducerCoordinator {
				coordCalls++
			}
			n := coordCalls
			totalCacheReads += res.Bins.Read
			attempts = append(attempts, ObservedWireAttempt{
				TransportID:  lid,
				Route:        r.URL.Path,
				ProducerKind: prod,
				StepIndex:    stepIdx,
				BodyDigest:   hex.EncodeToString(sum[:8]),
				InputTokens:  res.Bins.TotalInput,
				StatusCode:   http.StatusOK,
			})
			mu.Unlock()
			clk.Advance(1 * time.Second)

			switch {
			case prod != modelcall.ProducerCoordinator:
				writeOpenAIMultiToolOrTextResponse(w, fmt.Sprintf("chatcmpl_impl_%03d", stepIdx), res, nil, "ok")
			case n < totalCalls-1:
				writeOpenAIMultiToolOrTextResponse(w, fmt.Sprintf("chatcmpl_impl_%03d", stepIdx), res, []openAIToolCallSpec{{
					ID:   fmt.Sprintf("call_impl_%03d", n),
					Name: "read",
					Args: map[string]any{"path": fmt.Sprintf("pkg/mod%03d.go", n)},
				}}, "")
			case n == totalCalls-1:
				writeOpenAIMultiToolOrTextResponse(w, fmt.Sprintf("chatcmpl_impl_%03d", stepIdx), res, []openAIToolCallSpec{{
					ID:   fmt.Sprintf("call_impl_recall_%03d", n),
					Name: "recall",
					Args: map[string]any{
						"history": map[string]any{
							"through_ord": 900,
							"search":      "ImplAnchor001",
						},
					},
				}}, "")
			default:
				writeOpenAIMultiToolOrTextResponse(w, fmt.Sprintf("chatcmpl_impl_%03d", stepIdx), res, nil, "Implementation 300-call sweep complete; recalled ImplAnchor001.")
			}
		}))
		t.Cleanup(srv.Close)

		storeDir := t.TempDir()
		wiring.CleanupBundledRuntime(t, filepath.Join(storeDir, "config"))
		var h *wiring.Harness
		client := &re04ScreenedLoopbackClient{
			loopbackURL: srv.URL,
			policy:      oaiPolicy,
			registryFn: func() *llm.Registry {
				if h == nil || h.Sessions == nil || h.Sessions.Manager == nil {
					return nil
				}
				return h.Sessions.Manager.Coordinator.Model.LLMService.Registry
			},
		}
		h = wiring.BuildForTestAt(t, storeDir, wiring.WithLLMClient(client))
		configureHostWindow(h, 131072, compaction.WindowSourceAuto, totalCalls+10)

		workspaceDir := t.TempDir()
		testutil.FailErr(t, "write root AGENTS.md", os.WriteFile(filepath.Join(workspaceDir, "AGENTS.md"), []byte(strings.Repeat("Root policy directive. ", 600)), 0o600))
		testutil.FailErr(t, "mkdir pkg", os.MkdirAll(filepath.Join(workspaceDir, "pkg"), 0o700))
		for i := 1; i < totalCalls-1; i++ {
			body := fmt.Sprintf("package implpkg\n\nfunc ImplAnchor%03d() string { return \"impl-%03d\" }\n", i, i)
			testutil.FailErr(t, fmt.Sprintf("write pkg/mod%03d.go", i), os.WriteFile(filepath.Join(workspaceDir, "pkg", fmt.Sprintf("mod%03d.go", i)), []byte(body), 0o600))
		}

		askMode := api.SessionModeAsk
		sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Mode: &askMode}, workspaceDir)
		testutil.FailErr(t, "create session", err)

		ctx, cancel := context.WithTimeout(h.OwnerCtx(t, context.Background()), 120*time.Second)
		defer cancel()
		_, err = h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "Run the 300-call sustained implementation inspection and recall ImplAnchor001.")
		testutil.FailErr(t, "submit prompt", err)

		msgs := waitForAssistantText(t, ctx, h, sess.ID, "Implementation 300-call sweep complete", 100*time.Second)
		if !hasNonRejectedRecallContaining(msgs, "ImplAnchor001") {
			t.Fatal("implementation_long expected non-rejected recall tool recovery of ImplAnchor001")
		}

		mu.Lock()
		observed := append([]ObservedWireAttempt(nil), attempts...)
		reads := totalCacheReads
		mu.Unlock()
		if reads == 0 {
			t.Fatal("implementation_long expected warm prompt-cache reads across 300 turns")
		}

		manifest := AllowanceManifest{
			WorkloadID:   "implementation_long",
			WindowCellID: "131k_auto",
			SendInventory: []ProducerOccurrenceAllowance{{
				Kind:                  modelcall.ProducerCoordinator,
				Purpose:               "turn",
				ExpectedAttempts:      totalCalls,
				ExpectedSends:         totalCalls,
				MaxInputTokensPerSend: 131072,
				BudgetSource:          "compaction.yaml",
			}},
		}
		rep := ReconcileObservedAttempts(manifest, observed, ReconcileOptions{
			AllowedRoutes:      []string{"/chat/completions"},
			EnforceExactCounts: true,
		})
		if len(rep.Violations) > 0 {
			t.Fatalf("implementation_long 300-call reconciliation failed (%d attempts): %v", len(observed), rep.Violations)
		}
	})

	t.Run("implementation_long/1m_explicit/in_workload_above_auto_cap", func(t *testing.T) {
		// Drive real workspace reads inside a 1M explicit-window host session until
		// the real host-assembled transcript crosses cfg.MaxLiveBudgetTokens (196608)
		// DURING the workload (not a standalone synthetic payload).
		const readTurns = 36
		const totalCalls = readTurns + 2 // 36 reads + 1 recall + 1 final answer = 38 sends
		t0 := time.Date(2026, 12, 13, 15, 30, 0, 0, time.UTC)
		clk := promptcachesim.NewFakeClock(t0)
		sim := promptcachesim.NewSimulator(clk)
		counter := promptcachesim.NewFixtureCounter("pc03-host-1m-explicit", func(s string) int { return max(1, len(s)/4) })
		oaiPolicy := providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheAutomaticPrefix}
		oaiProf := promptcachesim.ResolveProfile(oaiPolicy, promptcachesim.GrammarOpenAIChat, "gpt-5.4", promptcachesim.WithResidency(pc03OpenAIResidency()))

		var mu sync.Mutex
		coordCalls := 0
		totalCacheReads := 0
		var attempts []ObservedWireAttempt

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			res, sErr := simulateOpenAIWireStrict(sim, raw, r.Header, oaiProf, counter)
			if sErr != nil {
				http.Error(w, sErr.Error(), http.StatusBadRequest)
				return
			}
			sum := sha256.Sum256(raw)
			lid := r.Header.Get(hdrLogicalID)
			prod := modelcall.SessionProducerKind(r.Header.Get(hdrProducer))
			stepIdx, _ := strconv.Atoi(r.Header.Get(hdrStepIndex))

			mu.Lock()
			if prod == modelcall.ProducerCoordinator {
				coordCalls++
			}
			n := coordCalls
			totalCacheReads += res.Bins.Read
			attempts = append(attempts, ObservedWireAttempt{
				TransportID:  lid,
				Route:        r.URL.Path,
				ProducerKind: prod,
				StepIndex:    stepIdx,
				BodyDigest:   hex.EncodeToString(sum[:8]),
				InputTokens:  res.Bins.TotalInput,
				StatusCode:   http.StatusOK,
			})
			mu.Unlock()
			clk.Advance(1 * time.Second)

			switch {
			case prod != modelcall.ProducerCoordinator:
				writeOpenAIMultiToolOrTextResponse(w, fmt.Sprintf("chatcmpl_1m_%02d", stepIdx), res, nil, "ok")
			case n <= readTurns:
				writeOpenAIMultiToolOrTextResponse(w, fmt.Sprintf("chatcmpl_1m_%02d", stepIdx), res, []openAIToolCallSpec{{
					ID:   fmt.Sprintf("call_1m_%02d", n),
					Name: "read",
					Args: map[string]any{"path": fmt.Sprintf("pkg/large%02d.go", n)},
				}}, "")
			case n == readTurns+1:
				writeOpenAIMultiToolOrTextResponse(w, fmt.Sprintf("chatcmpl_1m_%02d", stepIdx), res, []openAIToolCallSpec{{
					ID:   fmt.Sprintf("call_1m_recall_%02d", n),
					Name: "recall",
					Args: map[string]any{
						"history": map[string]any{
							"through_ord": 200,
							"search":      "ExplicitAnchor01",
						},
					},
				}}, "")
			default:
				writeOpenAIMultiToolOrTextResponse(w, fmt.Sprintf("chatcmpl_1m_%02d", stepIdx), res, nil, "1M explicit in-workload sweep complete; recalled ExplicitAnchor01.")
			}
		}))
		t.Cleanup(srv.Close)

		storeDir := t.TempDir()
		wiring.CleanupBundledRuntime(t, filepath.Join(storeDir, "config"))
		var h *wiring.Harness
		client := &re04ScreenedLoopbackClient{
			loopbackURL: srv.URL,
			policy:      oaiPolicy,
			registryFn: func() *llm.Registry {
				if h == nil || h.Sessions == nil || h.Sessions.Manager == nil {
					return nil
				}
				return h.Sessions.Manager.Coordinator.Model.LLMService.Registry
			},
		}
		h = wiring.BuildForTestAt(t, storeDir, wiring.WithLLMClient(client))
		configureHostWindow(h, 1048576, compaction.WindowSourceExplicit, totalCalls+10)

		workspaceDir := t.TempDir()
		testutil.FailErr(t, "mkdir pkg", os.MkdirAll(filepath.Join(workspaceDir, "pkg"), 0o700))
		// Each file is ~26 KB of real Go source (~6,500 tokens); 36 real reads accumulate
		// > 220,000 tokens in the real host transcript (> 196,608 auto cap, < 786,432 explicit cap).
		fillerLine := "// sustained explicit-window verification evidence line for host transcript accumulation\n"
		filler := strings.Repeat(fillerLine, 290)
		for i := 1; i <= readTurns; i++ {
			body := fmt.Sprintf("package largepkg\n\nfunc ExplicitAnchor%02d() string { return \"explicit-%02d\" }\n%s", i, i, filler)
			testutil.FailErr(t, fmt.Sprintf("write pkg/large%02d.go", i), os.WriteFile(filepath.Join(workspaceDir, "pkg", fmt.Sprintf("large%02d.go", i)), []byte(body), 0o600))
		}

		askMode := api.SessionModeAsk
		sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Mode: &askMode}, workspaceDir)
		testutil.FailErr(t, "create session", err)

		ctx, cancel := context.WithTimeout(h.OwnerCtx(t, context.Background()), 120*time.Second)
		defer cancel()
		gotCfg := h.Sessions.Manager.Limits.Compaction(ctx, sess)
		if gotCfg.WindowSource != compaction.WindowSourceExplicit || gotCfg.ModelContextWindow != 1048576 {
			t.Fatalf("1m_explicit config not active: %q/%d", gotCfg.WindowSource, gotCfg.ModelContextWindow)
		}

		_, err = h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "Inspect pkg/large01.go through pkg/large36.go in explicit 1M window mode and recall ExplicitAnchor01.")
		testutil.FailErr(t, "submit prompt", err)

		msgs := waitForAssistantText(t, ctx, h, sess.ID, "1M explicit in-workload sweep complete", 100*time.Second)
		if !hasNonRejectedRecallContaining(msgs, "ExplicitAnchor01") {
			t.Fatal("1m_explicit expected non-rejected recall tool recovery of ExplicitAnchor01")
		}

		mu.Lock()
		observed := append([]ObservedWireAttempt(nil), attempts...)
		reads := totalCacheReads
		mu.Unlock()
		if reads == 0 {
			t.Fatal("1m_explicit expected warm prompt-cache reads")
		}
		// Proof derived from real in-workload measured simulator InputTokens (not a standalone payload).
		testutil.FailErr(t, "1m_explicit in-workload send must exceed auto cap", verifyExplicitCellExceededAutoCap(observed, cfg.MaxLiveBudgetTokens))

		explicitLive := (1048576 * cfg.LiveBudgetPct) / 100
		manifest := AllowanceManifest{
			WorkloadID:   "implementation_long",
			WindowCellID: "1m_explicit",
			SendInventory: []ProducerOccurrenceAllowance{{
				Kind:                  modelcall.ProducerCoordinator,
				Purpose:               "turn",
				ExpectedAttempts:      totalCalls,
				ExpectedSends:         totalCalls,
				MaxInputTokensPerSend: explicitLive,
				BudgetSource:          "compaction.yaml",
			}},
		}
		rep := ReconcileObservedAttempts(manifest, observed, ReconcileOptions{
			AllowedRoutes:      []string{"/chat/completions"},
			EnforceExactCounts: true,
		})
		if len(rep.Violations) > 0 {
			t.Fatalf("1m_explicit reconciliation failed: %v", rep.Violations)
		}
	})
}

// TestPC03HostWorkloadWorkerFanout executes a real coordinator spawning 3
// parallel researcher workers via the host `task` tool + DrainPendingWorkerJobs,
// verifying real isolated worker child sessions, concurrent per-request
// correlation across ProducerCoordinator and ProducerWorker, warm cache reads,
// and strict reconciliation.
func TestPC03HostWorkloadWorkerFanout(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 16, 0, 0, 0, time.UTC)
	clk := promptcachesim.NewFakeClock(t0)
	sim := promptcachesim.NewSimulator(clk)
	counter := promptcachesim.NewFixtureCounter("pc03-host-worker-fanout", func(s string) int { return max(1, len(s)/4) })
	oaiPolicy := providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheAutomaticPrefix}
	oaiProf := promptcachesim.ResolveProfile(oaiPolicy, promptcachesim.GrammarOpenAIChat, "gpt-5.4", promptcachesim.WithResidency(pc03OpenAIResidency()))

	var mu sync.Mutex
	coordCalls := 0
	totalCacheReads := 0
	var attempts []ObservedWireAttempt

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		res, sErr := simulateOpenAIWireStrict(sim, raw, r.Header, oaiProf, counter)
		if sErr != nil {
			http.Error(w, sErr.Error(), http.StatusBadRequest)
			return
		}
		sum := sha256.Sum256(raw)
		lid := r.Header.Get(hdrLogicalID)
		prod := modelcall.SessionProducerKind(r.Header.Get(hdrProducer))
		stepIdx, _ := strconv.Atoi(r.Header.Get(hdrStepIndex))

		mu.Lock()
		if prod == modelcall.ProducerCoordinator {
			coordCalls++
		}
		n := coordCalls
		totalCacheReads += res.Bins.Read
		attempts = append(attempts, ObservedWireAttempt{
			TransportID:  lid,
			Route:        r.URL.Path,
			ProducerKind: prod,
			StepIndex:    stepIdx,
			BodyDigest:   hex.EncodeToString(sum[:8]),
			InputTokens:  res.Bins.TotalInput,
			StatusCode:   http.StatusOK,
		})
		mu.Unlock()
		clk.Advance(1 * time.Second)

		switch prod {
		case modelcall.ProducerCoordinator:
			if n == 1 {
				writeOpenAIMultiToolOrTextResponse(w, fmt.Sprintf("chatcmpl_wf_%d", stepIdx), res, []openAIToolCallSpec{
					{ID: "call_wf_a", Name: "task", Args: wiring.TaskToolArgs(orchestration.ProfileRepoResearcher, "Inspect worker_a.go and report WorkerAnchorA.")},
					{ID: "call_wf_b", Name: "task", Args: wiring.TaskToolArgs(orchestration.ProfileRepoResearcher, "Inspect worker_b.go and report WorkerAnchorB.")},
					{ID: "call_wf_c", Name: "task", Args: wiring.TaskToolArgs(orchestration.ProfileRepoResearcher, "Inspect worker_c.go and report WorkerAnchorC.")},
				}, "")
			} else {
				writeOpenAIMultiToolOrTextResponse(w, fmt.Sprintf("chatcmpl_wf_%d", stepIdx), res, nil, "Worker fanout complete across 3 parallel researcher workers.")
			}
		case modelcall.ProducerWorker:
			if !strings.Contains(string(raw), `"role":"tool"`) {
				writeOpenAIMultiToolOrTextResponse(w, fmt.Sprintf("chatcmpl_w_%d", stepIdx), res, []openAIToolCallSpec{{
					ID:   fmt.Sprintf("call_w_read_%d", stepIdx),
					Name: "read",
					Args: map[string]any{"path": "worker_a.go"},
				}}, "")
			} else {
				writeOpenAIMultiToolOrTextResponse(w, fmt.Sprintf("chatcmpl_w_%d", stepIdx), res, nil,
					wiring.MockWorkerCompletionJSON("complete", "Inspected worker_a.go and verified WorkerAnchorA.", []string{"inspect assigned module"}))
			}
		default:
			writeOpenAIMultiToolOrTextResponse(w, fmt.Sprintf("chatcmpl_u_%d", stepIdx), res, nil, "ok")
		}
	}))
	t.Cleanup(srv.Close)

	var h *wiring.Harness
	client := &re04ScreenedLoopbackClient{
		loopbackURL: srv.URL,
		policy:      oaiPolicy,
		registryFn: func() *llm.Registry {
			if h == nil || h.Sessions == nil || h.Sessions.Manager == nil {
				return nil
			}
			return h.Sessions.Manager.Coordinator.Model.LLMService.Registry
		},
	}
	h = wiring.BuildForTest(t, wiring.WithLLMClient(client))
	h.Start(t)

	workspaceDir := t.TempDir()
	testutil.FailErr(t, "write worker_a.go", os.WriteFile(filepath.Join(workspaceDir, "worker_a.go"), []byte("package wf\n\nfunc WorkerAnchorA() string { return \"A\" }\n"), 0o600))
	testutil.FailErr(t, "write worker_b.go", os.WriteFile(filepath.Join(workspaceDir, "worker_b.go"), []byte("package wf\n\nfunc WorkerAnchorB() string { return \"B\" }\n"), 0o600))
	testutil.FailErr(t, "write worker_c.go", os.WriteFile(filepath.Join(workspaceDir, "worker_c.go"), []byte("package wf\n\nfunc WorkerAnchorC() string { return \"C\" }\n"), 0o600))

	askMode := api.SessionModeAsk
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Mode: &askMode}, workspaceDir)
	testutil.FailErr(t, "create ask session", err)

	ctx, cancel := context.WithTimeout(h.OwnerCtx(t, context.Background()), 60*time.Second)
	defer cancel()
	_, err = h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "Fan out 3 parallel researcher workers to inspect worker_a.go, worker_b.go, and worker_c.go.")
	testutil.FailErr(t, "submit worker fanout prompt", err)

	testutil.FailErr(t, "DrainPendingWorkerJobs", wiring.DrainPendingWorkerJobs(ctx, h, sess.ProjectID, sess.ID))
	waitForAssistantText(t, ctx, h, sess.ID, "Worker fanout complete", 30*time.Second)

	mu.Lock()
	observed := append([]ObservedWireAttempt(nil), attempts...)
	reads := totalCacheReads
	mu.Unlock()

	if reads == 0 {
		t.Fatal("worker_fanout expected warm prompt-cache reads")
	}
	coordSeen := 0
	workerSeen := 0
	for _, att := range observed {
		switch att.ProducerKind {
		case modelcall.ProducerCoordinator:
			coordSeen++
		case modelcall.ProducerWorker:
			workerSeen++
		}
	}
	if coordSeen < 2 || workerSeen < 6 {
		t.Fatalf("worker_fanout expected >=2 coordinator and >=6 worker sends (3 workers × 2 turns), got coord=%d worker=%d", coordSeen, workerSeen)
	}

	fanoutManifest := AllowanceManifest{
		WorkloadID:   "worker_fanout",
		WindowCellID: "131k_auto",
		SendInventory: []ProducerOccurrenceAllowance{
			{
				Kind:                  modelcall.ProducerCoordinator,
				Purpose:               "turn",
				ExpectedAttempts:      coordSeen,
				ExpectedSends:         coordSeen,
				MaxInputTokensPerSend: 131072,
				BudgetSource:          "compaction.yaml",
			},
			{
				Kind:                  modelcall.ProducerWorker,
				Purpose:               "turn",
				ExpectedAttempts:      workerSeen,
				ExpectedSends:         workerSeen,
				MaxInputTokensPerSend: 131072,
				BudgetSource:          "compaction.yaml",
			},
		},
	}
	rep := ReconcileObservedAttempts(fanoutManifest, observed, ReconcileOptions{
		AllowedRoutes:      []string{"/chat/completions"},
		EnforceExactCounts: true,
	})
	if len(rep.Violations) > 0 {
		t.Fatalf("worker_fanout reconciliation failed: %v", rep.Violations)
	}
}

// TestPC03HostWorkloadRestartMidSessionAt150 executes a real 300-call session
// split across a full service and SQLite store restart at call 150 using
// wiring.BuildForTestAt on a shared storeDir while keeping the resident
// promptcachesim.Simulator warm:
//   - Boot 1 executes calls 1..150 (149 real reads + checkpoint answer) and shuts down.
//   - Boot 2 reopens the same SQLite store, executes calls 151..300 (148 real reads +
//     real `recall` recovery of Boot 1's RestartAnchor001 + final answer), verifies
//     warm post-restart provider cache reuse, and reconciles exact 300 sends.
func TestPC03HostWorkloadRestartMidSessionAt150(t *testing.T) {
	const restartCall = 150
	const totalCalls = 300

	t0 := time.Date(2026, 12, 13, 17, 0, 0, 0, time.UTC)
	clk := promptcachesim.NewFakeClock(t0)
	sim := promptcachesim.NewSimulator(clk)
	counter := promptcachesim.NewFixtureCounter("pc03-host-restart-150", func(s string) int { return max(1, len(s)/4) })
	oaiPolicy := providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheAutomaticPrefix}
	oaiProf := promptcachesim.ResolveProfile(oaiPolicy, promptcachesim.GrammarOpenAIChat, "gpt-5.4", promptcachesim.WithResidency(pc03OpenAIResidency()))

	var mu sync.Mutex
	coordCalls := 0
	postRestartReads := 0
	var attempts []ObservedWireAttempt

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		res, sErr := simulateOpenAIWireStrict(sim, raw, r.Header, oaiProf, counter)
		if sErr != nil {
			http.Error(w, sErr.Error(), http.StatusBadRequest)
			return
		}
		sum := sha256.Sum256(raw)
		lid := r.Header.Get(hdrLogicalID)
		prod := modelcall.SessionProducerKind(r.Header.Get(hdrProducer))
		stepIdx, _ := strconv.Atoi(r.Header.Get(hdrStepIndex))

		mu.Lock()
		if prod == modelcall.ProducerCoordinator {
			coordCalls++
		}
		n := coordCalls
		if n > restartCall {
			postRestartReads += res.Bins.Read
		}
		attempts = append(attempts, ObservedWireAttempt{
			TransportID:  lid,
			Route:        r.URL.Path,
			ProducerKind: prod,
			StepIndex:    stepIdx,
			BodyDigest:   hex.EncodeToString(sum[:8]),
			InputTokens:  res.Bins.TotalInput,
			StatusCode:   http.StatusOK,
		})
		mu.Unlock()
		clk.Advance(1 * time.Second)

		switch {
		case prod != modelcall.ProducerCoordinator:
			writeOpenAIMultiToolOrTextResponse(w, fmt.Sprintf("chatcmpl_r150_%03d", stepIdx), res, nil, "ok")
		case n < restartCall:
			writeOpenAIMultiToolOrTextResponse(w, fmt.Sprintf("chatcmpl_r150_%03d", stepIdx), res, []openAIToolCallSpec{{
				ID:   fmt.Sprintf("call_r150_%03d", n),
				Name: "read",
				Args: map[string]any{"path": fmt.Sprintf("pkg/mod%03d.go", n)},
			}}, "")
		case n == restartCall:
			writeOpenAIMultiToolOrTextResponse(w, fmt.Sprintf("chatcmpl_r150_%03d", stepIdx), res, nil, "Pre-restart checkpoint at call 150: RestartAnchor001 persisted.")
		case n < totalCalls-1:
			writeOpenAIMultiToolOrTextResponse(w, fmt.Sprintf("chatcmpl_r150_%03d", stepIdx), res, []openAIToolCallSpec{{
				ID:   fmt.Sprintf("call_r150_%03d", n),
				Name: "read",
				Args: map[string]any{"path": fmt.Sprintf("pkg/mod%03d.go", n)},
			}}, "")
		case n == totalCalls-1:
			writeOpenAIMultiToolOrTextResponse(w, fmt.Sprintf("chatcmpl_r150_%03d", stepIdx), res, []openAIToolCallSpec{{
				ID:   fmt.Sprintf("call_r150_recall_%03d", n),
				Name: "recall",
				Args: map[string]any{
					"history": map[string]any{
						"through_ord": 900,
						"search":      "RestartAnchor001",
					},
				},
			}}, "")
		default:
			writeOpenAIMultiToolOrTextResponse(w, fmt.Sprintf("chatcmpl_r150_%03d", stepIdx), res, nil, "Post-restart 300-call session complete; recalled RestartAnchor001 across restart.")
		}
	}))
	t.Cleanup(srv.Close)

	storeDir := t.TempDir()
	wiring.CleanupBundledRuntime(t, filepath.Join(storeDir, "config"))
	workspaceDir := t.TempDir()
	testutil.FailErr(t, "mkdir pkg", os.MkdirAll(filepath.Join(workspaceDir, "pkg"), 0o700))
	for i := 1; i < totalCalls; i++ {
		body := fmt.Sprintf("package restartpkg\n\nfunc RestartAnchor%03d() string { return \"restart-%03d\" }\n", i, i)
		testutil.FailErr(t, fmt.Sprintf("write pkg/mod%03d.go", i), os.WriteFile(filepath.Join(workspaceDir, "pkg", fmt.Sprintf("mod%03d.go", i)), []byte(body), 0o600))
	}

	var sessID string

	// Boot 1: calls 1..150, then shut down ServeApp cleanly.
	t.Run("boot_1_calls_1_to_150", func(t *testing.T) {
		var h1 *wiring.Harness
		client1 := &re04ScreenedLoopbackClient{
			loopbackURL: srv.URL,
			policy:      oaiPolicy,
			registryFn: func() *llm.Registry {
				if h1 == nil || h1.Sessions == nil || h1.Sessions.Manager == nil {
					return nil
				}
				return h1.Sessions.Manager.Coordinator.Model.LLMService.Registry
			},
		}
		h1 = wiring.BuildForTestAt(t, storeDir, wiring.WithLLMClient(client1))
		configureHostWindow(h1, 131072, compaction.WindowSourceAuto, totalCalls+10)

		askMode := api.SessionModeAsk
		sess, err := h1.CreateHarnessSession(t, api.CreateSessionRequest{Mode: &askMode}, workspaceDir)
		testutil.FailErr(t, "create session", err)
		sessID = sess.ID

		ctx, cancel := context.WithTimeout(h1.OwnerCtx(t, context.Background()), 120*time.Second)
		defer cancel()
		_, err = h1.Sessions.Manager.Submissions.Prompt(ctx, sessID, "Inspect modules 001..149 and checkpoint at call 150.")
		testutil.FailErr(t, "submit boot 1 prompt", err)

		waitForAssistantText(t, ctx, h1, sessID, "Pre-restart checkpoint at call 150", 100*time.Second)
		mu.Lock()
		gotBoot1 := coordCalls
		mu.Unlock()
		if gotBoot1 != restartCall {
			t.Fatalf("boot 1 coordinator calls = %d, want %d", gotBoot1, restartCall)
		}
	})

	// Boot 2: fresh ServeApp on the same storeDir while provider cache simulator remains warm.
	var h2 *wiring.Harness
	client2 := &re04ScreenedLoopbackClient{
		loopbackURL: srv.URL,
		policy:      oaiPolicy,
		registryFn: func() *llm.Registry {
			if h2 == nil || h2.Sessions == nil || h2.Sessions.Manager == nil {
				return nil
			}
			return h2.Sessions.Manager.Coordinator.Model.LLMService.Registry
		},
	}
	h2 = wiring.BuildForTestAt(t, storeDir, wiring.WithLLMClient(client2))
	configureHostWindow(h2, 131072, compaction.WindowSourceAuto, totalCalls+10)

	ctx, cancel := context.WithTimeout(h2.OwnerCtx(t, context.Background()), 120*time.Second)
	defer cancel()

	reopened, err := h2.Store.Sessions.Get(ctx, sessID)
	testutil.FailErr(t, "reopen session from store", err)
	if reopened.ID != sessID {
		t.Fatalf("reopened session ID = %q, want %q", reopened.ID, sessID)
	}

	_, err = h2.Sessions.Manager.Submissions.Prompt(ctx, sessID, "Continue after restart at call 150, inspect modules 151..298, and recall RestartAnchor001.")
	testutil.FailErr(t, "submit boot 2 prompt", err)

	msgs := waitForAssistantText(t, ctx, h2, sessID, "Post-restart 300-call session complete", 100*time.Second)
	if !hasNonRejectedRecallContaining(msgs, "RestartAnchor001") {
		t.Fatal("restart_mid_session expected post-restart recall tool recovery of Boot 1 RestartAnchor001")
	}

	mu.Lock()
	observed := append([]ObservedWireAttempt(nil), attempts...)
	readsAfterRestart := postRestartReads
	mu.Unlock()

	if readsAfterRestart == 0 {
		t.Fatal("restart_mid_session expected warm resident provider cache reads after Boot 2 restart")
	}

	manifest := AllowanceManifest{
		WorkloadID:   "restart_mid_session",
		WindowCellID: "131k_auto",
		SendInventory: []ProducerOccurrenceAllowance{{
			Kind:                  modelcall.ProducerCoordinator,
			Purpose:               "turn",
			ExpectedAttempts:      totalCalls,
			ExpectedSends:         totalCalls,
			MaxInputTokensPerSend: 131072,
			BudgetSource:          "compaction.yaml",
		}},
	}
	rep := ReconcileObservedAttempts(manifest, observed, ReconcileOptions{
		AllowedRoutes:      []string{"/chat/completions"},
		EnforceExactCounts: true,
	})
	if len(rep.Violations) > 0 {
		t.Fatalf("restart_mid_session 300-call reconciliation failed (%d attempts): %v", len(observed), rep.Violations)
	}
}
