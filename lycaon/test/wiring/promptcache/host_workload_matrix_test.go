package promptcache

import (
	"bytes"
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
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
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

func writeOpenAIMultiToolOrTextResponse(w http.ResponseWriter, rawReq []byte, id string, res *promptcachesim.SimResult, calls []openAIToolCallSpec, text string) {
	isStream := strings.Contains(string(rawReq), `"stream":true`)
	usage := map[string]any{
		"prompt_tokens":     res.Bins.TotalInput,
		"completion_tokens": 24,
		"prompt_tokens_details": map[string]any{
			"cached_tokens": res.Bins.Read,
		},
	}
	finishReason := "stop"
	if isStream {
		w.Header().Set("content-type", "text/event-stream")
		delta := map[string]any{"role": "assistant"}
		if len(calls) > 0 {
			wireCalls := make([]map[string]any, 0, len(calls))
			for idx, c := range calls {
				rawArgs, _ := json.Marshal(c.Args)
				wireCalls = append(wireCalls, map[string]any{
					"index": idx,
					"id":    c.ID,
					"type":  "function",
					"function": map[string]any{
						"name":      c.Name,
						"arguments": string(rawArgs),
					},
				})
			}
			delta["tool_calls"] = wireCalls
			finishReason = "tool_calls"
		} else {
			delta["content"] = text
		}
		frame, _ := json.Marshal(map[string]any{
			"id": id,
			"choices": []map[string]any{{
				"index":         0,
				"delta":         delta,
				"finish_reason": finishReason,
			}},
			"usage": usage,
		})
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", frame)
		return
	}
	w.Header().Set("content-type", "application/json")
	msg := map[string]any{"role": "assistant"}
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
		"usage": usage,
	})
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

// submitPromptWithProgressWatchdog runs a blocking Submissions.Prompt under a
// cancellable child context while monitoring live wire-call progress. If no new
// progress occurs for stallLimit, it cancels the child context, waits for clean
// Prompt teardown, and fails the test with a no-progress diagnostic.
func submitPromptWithProgressWatchdog(
	t *testing.T,
	parentCtx context.Context,
	h *wiring.Harness,
	sessID, prompt string,
	stallLimit time.Duration,
	progressFn func() int,
) {
	t.Helper()
	runCtx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	start := time.Now()
	done := make(chan struct{})
	var stallMu sync.Mutex
	stalled := false
	stallProgress := 0
	var stalledFor time.Duration

	var wg sync.WaitGroup
	if progressFn != nil && stallLimit > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ticker := time.NewTicker(100 * time.Millisecond)
			defer ticker.Stop()
			lastProgress := progressFn()
			lastProgressAt := time.Now()
			for {
				select {
				case <-done:
					return
				case <-parentCtx.Done():
					return
				case <-ticker.C:
					cur := progressFn()
					if cur != lastProgress {
						lastProgress = cur
						lastProgressAt = time.Now()
					} else if elapsed := time.Since(lastProgressAt); elapsed > stallLimit {
						stallMu.Lock()
						stalled = true
						stallProgress = cur
						stalledFor = elapsed
						stallMu.Unlock()
						cancel()
						return
					}
				}
			}
		}()
	}

	_, err := h.Sessions.Manager.Submissions.Prompt(runCtx, sessID, prompt)
	close(done)
	wg.Wait()

	stallMu.Lock()
	wasStalled := stalled
	curProg := stallProgress
	stallDur := stalledFor
	stallMu.Unlock()
	if wasStalled {
		t.Fatalf("no-progress stall during Submissions.Prompt in session %s: progress=%d stalled_for=%s elapsed=%s prompt_err=%v",
			sessID, curProg, stallDur.Round(time.Millisecond), time.Since(start).Round(time.Millisecond), err)
	}
	testutil.FailErr(t, "submit prompt", err)
}

func waitForAssistantTextWithProgress(
	t *testing.T,
	ctx context.Context,
	h *wiring.Harness,
	sessID, substr string,
	maxTotal, stallLimit time.Duration,
	progressFn func() int,
) []api.Message {
	t.Helper()
	start := time.Now()
	deadline := start.Add(maxTotal)
	lastProgress := -1
	lastProgressAt := start
	for time.Now().Before(deadline) {
		msgs, err := h.Store.Transcript.GetMessages(ctx, sessID)
		testutil.FailErr(t, "get transcript", err)
		for _, m := range msgs {
			if m.Role == api.MessageRoleAssistant && strings.Contains(m.Content, substr) {
				return msgs
			}
		}
		if progressFn != nil {
			cur := progressFn()
			if cur != lastProgress {
				lastProgress = cur
				lastProgressAt = time.Now()
			} else if stallLimit > 0 && time.Since(lastProgressAt) > stallLimit {
				t.Fatalf("no-progress stall waiting for %q in session %s: progress=%d stalled_for=%s elapsed=%s messages=%d lastRecall={%s}",
					substr, sessID, cur, time.Since(lastProgressAt).Round(time.Millisecond),
					time.Since(start).Round(time.Millisecond), len(msgs), lastRecallDiagnostic(msgs))
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	msgs, _ := h.Store.Transcript.GetMessages(ctx, sessID)
	cur := -1
	if progressFn != nil {
		cur = progressFn()
	}
	t.Fatalf("timed out waiting for assistant text %q in session %s (progress=%d elapsed=%s messages=%d)",
		substr, sessID, cur, time.Since(start).Round(time.Millisecond), len(msgs))
	return nil
}

// lastRecallDiagnostic returns a concise summary of the most recent recall tool
// result for failure diagnosis.
func lastRecallDiagnostic(msgs []api.Message) string {
	var last string
	for _, m := range msgs {
		if m.Role == api.MessageRoleTool && m.ToolResult != nil && m.ToolResult.Tool == "recall" {
			preview := strings.TrimSpace(m.Content + "\n" + m.ToolResult.Content)
			if len(preview) > 150 {
				preview = preview[:150]
			}
			last = fmt.Sprintf("outcome=%q body=%q", m.ToolResult.Outcome, preview)
		}
	}
	return last
}

// resolveWorkerBriefFromUserMessages decodes the worker's outbound wire
// request and inspects ONLY role="user" messages to identify the worker's
// scoped assignment without matching filenames in shared parent context.
func resolveWorkerBriefFromUserMessages(raw []byte) (jobID, filePath, anchor string, err error) {
	var wire struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if uErr := json.Unmarshal(raw, &wire); uErr != nil {
		return "", "", "", fmt.Errorf("decode worker wire request: %w", uErr)
	}
	var userBuf strings.Builder
	for _, m := range wire.Messages {
		if m.Role != "user" {
			continue
		}
		var text string
		if uErr := json.Unmarshal(m.Content, &text); uErr != nil {
			text = string(m.Content)
		}
		userBuf.WriteString(text)
		userBuf.WriteByte('\n')
	}
	userText := userBuf.String()
	type spec struct {
		jobID, filePath, anchor string
	}
	candidates := []spec{
		{"worker_a", "worker_a.go", "WorkerAnchorA"},
		{"worker_b", "worker_b.go", "WorkerAnchorB"},
		{"worker_c", "worker_c.go", "WorkerAnchorC"},
	}
	var matched []spec
	for _, c := range candidates {
		if strings.Contains(userText, c.filePath) {
			matched = append(matched, c)
		}
	}
	if len(matched) != 1 {
		return "", "", "", fmt.Errorf("ambiguous or missing scoped worker brief in user messages (matched=%d)", len(matched))
	}
	return matched[0].jobID, matched[0].filePath, matched[0].anchor, nil
}

// verifyWorkerFanoutResults enforces independent per-job send counts and
// distinct per-job hidden payloads in deterministic sorted job order (catching
// swapped results and per-job count skew even when aggregate worker totals match).
func verifyWorkerFanoutResults(jobSends map[string]int, jobPayloads map[string]string, expectedSendsPerJob int, expectedHiddenByJob map[string]string) error {
	jobs := make([]string, 0, len(expectedHiddenByJob))
	for job := range expectedHiddenByJob {
		jobs = append(jobs, job)
	}
	slices.Sort(jobs)
	for _, job := range jobs {
		wantHidden := expectedHiddenByJob[job]
		if got := jobSends[job]; got != expectedSendsPerJob {
			return fmt.Errorf("worker job send count mismatch (%s): got %d, want %d", job, got, expectedSendsPerJob)
		}
		payload := jobPayloads[job]
		if !strings.Contains(payload, wantHidden) {
			return fmt.Errorf("swapped/mismatched payload (%s): missing %q", job, wantHidden)
		}
		for _, otherJob := range jobs {
			otherHidden := expectedHiddenByJob[otherJob]
			if otherJob != job && strings.Contains(payload, otherHidden) {
				return fmt.Errorf("swapped/mismatched payload (%s): unexpectedly contains %s's %q", job, otherJob, otherHidden)
			}
		}
	}
	return nil
}

// TestPC03HostWorkloadImplementationLong300 executes the sustained 300-call
// implementation workload (with real history eviction before hidden-value
// recall) plus the supplemental explicit 1M in-workload above-cap proof through
// real host wiring (wiring.BuildForTestAt + Submissions.Prompt + production
// Registry.Get decorator chain + real SQLite persistence + real read/recall
// tools + strict promptcachesim.Simulator).
func TestPC03HostWorkloadImplementationLong300(t *testing.T) {
	cfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "LoadConfigBudgetSnapshot", err)

	t.Run("implementation_long/32k_auto/300_calls_eviction_and_hidden_recall", func(t *testing.T) {
		const totalCalls = 300
		const hiddenSentinel = "HIDDEN_SENTINEL_IMPL_7492"
		t0 := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
		clk := promptcachesim.NewFakeClock(t0)
		sim := promptcachesim.NewSimulator(clk)
		counter := promptcachesim.NewFixtureCounter("pc03-host-impl-300", func(s string) int { return max(1, len(s)/4) })
		oaiPolicy := providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheAutomaticPrefix}
		oaiProf := promptcachesim.ResolveProfile(oaiPolicy, promptcachesim.GrammarOpenAIChat, "gpt-5.4", promptcachesim.WithResidency(pc03OpenAIResidency()))

		var mu sync.Mutex
		coordCalls := 0
		totalCacheReads := 0
		sawHiddenInActiveTurn2 := false
		sawHiddenEvictedBeforeRecall := false
		var step2RecallErr string
		var finalTurnWire []byte
		var attempts []ObservedWireAttempt

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			lid, prod, stepIdx, routeID := extractRequestCorrelation(r)
			res, sErr := simulateOpenAIWireStrict(sim, raw, r.Header, oaiProf, counter, routeID, "pc03-impl-32k-route", "gpt-5.4")
			if sErr != nil {
				http.Error(w, sErr.Error(), http.StatusBadRequest)
				return
			}
			sum := sha256.Sum256(raw)

			mu.Lock()
			if prod == modelcall.ProducerCoordinator {
				coordCalls++
				totalCacheReads += res.Bins.Read
				if coordCalls == totalCalls {
					finalTurnWire = append([]byte(nil), raw...)
				}
			}
			n := coordCalls
			if prod == modelcall.ProducerCoordinator && n == 2 && strings.Contains(string(raw), hiddenSentinel) {
				sawHiddenInActiveTurn2 = true
			}
			if prod == modelcall.ProducerCoordinator && n == totalCalls-2 && !strings.Contains(string(raw), hiddenSentinel) {
				sawHiddenEvictedBeforeRecall = true
			}
			attempts = append(attempts, ObservedWireAttempt{
				TransportID:  lid,
				Route:        r.URL.Path,
				RouteID:      routeID,
				Model:        res.Model,
				EndpointPath: r.URL.Path,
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
				writeOpenAIMultiToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_impl_%03d", stepIdx), res, nil, "ok")
			case n < totalCalls-2:
				writeOpenAIMultiToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_impl_%03d", stepIdx), res, []openAIToolCallSpec{{
					ID:   fmt.Sprintf("call_impl_%03d", n),
					Name: "command",
					Args: map[string]any{"command": fmt.Sprintf("cat pkg/mod%03d.go", n)},
				}}, "")
			case n == totalCalls-2:
				// Step 1 of recall: index search by ImplAnchor001 (NOT the hidden sentinel).
				writeOpenAIMultiToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_impl_%03d", stepIdx), res, []openAIToolCallSpec{{
					ID:   fmt.Sprintf("call_impl_recall_idx_%03d", n),
					Name: "recall",
					Args: map[string]any{
						"history": map[string]any{
							"through_ord": 900,
							"search":      "ImplAnchor001",
						},
					},
				}}, "")
			case n == totalCalls-1:
				// Step 2 of recall: fetch full recorded tool body using returned
				// message_id and source_seq (without search).
				msgID, sourceSeq, tErr := extractRecallToolTarget(raw)
				if tErr != nil {
					mu.Lock()
					step2RecallErr = tErr.Error()
					mu.Unlock()
					http.Error(w, tErr.Error(), http.StatusBadRequest)
					return
				}
				writeOpenAIMultiToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_impl_%03d", stepIdx), res, []openAIToolCallSpec{{
					ID:   fmt.Sprintf("call_impl_recall_rec_%03d", n),
					Name: "recall",
					Args: map[string]any{
						"history": map[string]any{
							"through_ord": 900,
							"message_id":  msgID,
							"source_seq":  sourceSeq,
							"format":      "record",
							"body_runes":  4096,
						},
					},
				}}, "")
			default:
				writeOpenAIMultiToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_impl_%03d", stepIdx), res, nil, "Implementation 300-call sweep complete.")
			}
		}))
		t.Cleanup(srv.Close)

		storeDir := t.TempDir()
		wiring.CleanupBundledRuntime(t, filepath.Join(storeDir, "config"))
		var h *wiring.Harness
		client := &re04ScreenedLoopbackClient{
			loopbackURL:  srv.URL,
			policy:       oaiPolicy,
			providerID:   "pc03-impl-32k-route",
			modelID:      "gpt-5.4",
			windowTokens: 32768,
			bootID:       "impl-32k-boot1",
			registryFn: func() *llm.Registry {
				if h == nil || h.Sessions == nil || h.Sessions.Manager == nil {
					return nil
				}
				return h.Sessions.Manager.Coordinator.Model.LLMService.Registry
			},
		}
		h = wiring.BuildForTestAt(t, storeDir, wiring.WithLLMClient(client), wiring.WithUtilityCallsPolicy(llm.UtilityCallsDisabled))
		client.RegisterEager(t, h, compaction.WindowSourceAuto, totalCalls+10)

		workspaceDir := t.TempDir()
		testutil.FailErr(t, "write root AGENTS.md", os.WriteFile(filepath.Join(workspaceDir, "AGENTS.md"), []byte(strings.Repeat("Root policy directive. ", 200)), 0o600))
		testutil.FailErr(t, "mkdir pkg", os.MkdirAll(filepath.Join(workspaceDir, "pkg"), 0o700))
		// ~750 bytes per file × 298 reads ≈ 223 KB (~55k tokens) exceeds the 32K live budget (24,576),
		// causing real host history fitting to evict turn 1's mod001.go result before recall at call 299.
		moduleFiller := strings.Repeat("// implementation module verification evidence line\n", 14)
		for i := 1; i < totalCalls-2; i++ {
			hiddenLine := ""
			if i == 1 {
				hiddenLine = fmt.Sprintf("const hiddenImplValue = %q\n", hiddenSentinel)
			}
			body := fmt.Sprintf("package implpkg\n\n// source: pkg/mod%03d.go\nfunc ImplAnchor%03d() string { return \"impl-%03d\" }\n%s%s", i, i, i, hiddenLine, moduleFiller)
			testutil.FailErr(t, fmt.Sprintf("write pkg/mod%03d.go", i), os.WriteFile(filepath.Join(workspaceDir, "pkg", fmt.Sprintf("mod%03d.go", i)), []byte(body), 0o600))
		}

		askMode := api.SessionModeAsk
		sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Mode: &askMode, ProviderID: client.providerID, Model: client.modelID}, workspaceDir)
		testutil.FailErr(t, "create session", err)

		ctx, cancel := context.WithTimeout(h.OwnerCtx(t, context.Background()), 6*time.Minute)
		defer cancel()
		verifySessionAndPlannerBinding(t, ctx, h, sess.ID, client, compaction.WindowSourceAuto)
		progressFn := func() int {
			mu.Lock()
			defer mu.Unlock()
			return coordCalls
		}
		submitPromptWithProgressWatchdog(t, ctx, h, sess.ID,
			"Run the 300-call sustained implementation inspection of pkg/mod001.go through pkg/mod297.go and recall ImplAnchor001.",
			30*time.Second, progressFn)

		msgs := waitForAssistantTextWithProgress(t, ctx, h, sess.ID, "Implementation 300-call sweep complete", 5*time.Minute, 30*time.Second, progressFn)

		mu.Lock()
		observed := append([]ObservedWireAttempt(nil), attempts...)
		reads := totalCacheReads
		inTurn2 := sawHiddenInActiveTurn2
		evicted := sawHiddenEvictedBeforeRecall
		wireFinal := append([]byte(nil), finalTurnWire...)
		gotStep2Err := step2RecallErr
		mu.Unlock()

		if !inTurn2 {
			t.Fatal("implementation_long expected hidden sentinel from mod001.go to enter active history on turn 2")
		}
		if !evicted {
			t.Fatal("implementation_long expected turn 1 hidden sentinel to leave active wire history under 32K window before recall at call 298")
		}
		verifyTwoStepRecallRecovery(t, "implementation_long", msgs, wireFinal, hiddenSentinel, "mod001.go", gotStep2Err)
		if reads == 0 {
			t.Fatal("implementation_long expected warm prompt-cache reads across 300 turns")
		}

		// Pre-declared independent expectation for 300 coordinator sends + 1 session_title.
		manifest := AllowanceManifest{
			WorkloadID:   "implementation_long",
			WindowCellID: "32k_auto",
			SendInventory: []ProducerOccurrenceAllowance{
				{
					Kind:                  modelcall.ProducerCoordinator,
					Purpose:               "turn",
					ExpectedAttempts:      totalCalls,
					ExpectedSends:         totalCalls,
					MaxInputTokensPerSend: 32768,
					BudgetSource:          "compaction.yaml",
				},
				{
					Kind:                  modelcall.ProducerSessionTitle,
					Purpose:               "session_title",
					ExpectedAttempts:      1,
					ExpectedSends:         1,
					MaxInputTokensPerSend: 32768,
					BudgetSource:          "route_residual_capacity",
				},
			},
		}
		rep := ReconcileObservedAttempts(manifest, observed, ReconcileOptions{
			AllowedRoutes:      []string{"/chat/completions"},
			AllowedRouteIDs:    []string{"pc03-impl-32k-route"},
			AllowedModels:      []string{"gpt-5.4"},
			EnforceExactCounts: true,
		})
		if len(rep.Violations) > 0 {
			t.Fatalf("implementation_long 300-call reconciliation failed (%d attempts): %v", len(observed), rep.Violations)
		}
	})

	t.Run("implementation_long/1m_explicit/supplemental_in_workload_above_auto_cap", func(t *testing.T) {
		// Supplemental 38-send explicit 1M window proof: drives real workspace reads
		// inside a host session until the real host-assembled transcript crosses
		// cfg.MaxLiveBudgetTokens (196608) DURING the workload itself.
		const readTurns = 35
		const totalCalls = readTurns + 3
		const hiddenSentinel = "HIDDEN_SENTINEL_1M_5519"
		t0 := time.Date(2026, 12, 13, 15, 30, 0, 0, time.UTC)
		clk := promptcachesim.NewFakeClock(t0)
		sim := promptcachesim.NewSimulator(clk)
		counter := promptcachesim.NewFixtureCounter("pc03-host-1m-explicit", func(s string) int { return max(1, len(s)/4) })
		oaiPolicy := providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheAutomaticPrefix}
		oaiProf := promptcachesim.ResolveProfile(oaiPolicy, promptcachesim.GrammarOpenAIChat, "gpt-5.4", promptcachesim.WithResidency(pc03OpenAIResidency()))

		var mu sync.Mutex
		coordCalls := 0
		totalCacheReads := 0
		var step2RecallErr string
		var finalTurnWire []byte
		var attempts []ObservedWireAttempt

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			lid, prod, stepIdx, routeID := extractRequestCorrelation(r)
			res, sErr := simulateOpenAIWireStrict(sim, raw, r.Header, oaiProf, counter, routeID, "pc03-impl-1m-route", "gpt-5.4")
			if sErr != nil {
				http.Error(w, sErr.Error(), http.StatusBadRequest)
				return
			}
			sum := sha256.Sum256(raw)

			mu.Lock()
			if prod == modelcall.ProducerCoordinator {
				coordCalls++
				totalCacheReads += res.Bins.Read
				if coordCalls == totalCalls {
					finalTurnWire = append([]byte(nil), raw...)
				}
			}
			n := coordCalls
			attempts = append(attempts, ObservedWireAttempt{
				TransportID:  lid,
				Route:        r.URL.Path,
				RouteID:      routeID,
				Model:        res.Model,
				EndpointPath: r.URL.Path,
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
				writeOpenAIMultiToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_1m_%02d", stepIdx), res, nil, "ok")
			case n <= readTurns:
				writeOpenAIMultiToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_1m_%02d", stepIdx), res, []openAIToolCallSpec{{
					ID:   fmt.Sprintf("call_1m_%02d", n),
					Name: "command",
					Args: map[string]any{"command": fmt.Sprintf("cat pkg/large%02d.go", n)},
				}}, "")
			case n == readTurns+1:
				writeOpenAIMultiToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_1m_%02d", stepIdx), res, []openAIToolCallSpec{{
					ID:   fmt.Sprintf("call_1m_recall_idx_%02d", n),
					Name: "recall",
					Args: map[string]any{
						"history": map[string]any{
							"through_ord": 200,
							"search":      "ExplicitAnchor01",
						},
					},
				}}, "")
			case n == readTurns+2:
				msgID, sourceSeq, tErr := extractRecallToolTarget(raw)
				if tErr != nil {
					mu.Lock()
					step2RecallErr = tErr.Error()
					mu.Unlock()
					http.Error(w, tErr.Error(), http.StatusBadRequest)
					return
				}
				writeOpenAIMultiToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_1m_%02d", stepIdx), res, []openAIToolCallSpec{{
					ID:   fmt.Sprintf("call_1m_recall_rec_%02d", n),
					Name: "recall",
					Args: map[string]any{
						"history": map[string]any{
							"through_ord": 200,
							"message_id":  msgID,
							"source_seq":  sourceSeq,
							"format":      "record",
							"body_runes":  4096,
						},
					},
				}}, "")
			default:
				writeOpenAIMultiToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_1m_%02d", stepIdx), res, nil, "1M explicit in-workload sweep complete.")
			}
		}))
		t.Cleanup(srv.Close)

		storeDir := t.TempDir()
		wiring.CleanupBundledRuntime(t, filepath.Join(storeDir, "config"))
		var h *wiring.Harness
		client := &re04ScreenedLoopbackClient{
			loopbackURL:  srv.URL,
			policy:       oaiPolicy,
			providerID:   "pc03-impl-1m-route",
			modelID:      "gpt-5.4",
			windowTokens: 1048576,
			bootID:       "impl-1m-boot1",
			registryFn: func() *llm.Registry {
				if h == nil || h.Sessions == nil || h.Sessions.Manager == nil {
					return nil
				}
				return h.Sessions.Manager.Coordinator.Model.LLMService.Registry
			},
		}
		h = wiring.BuildForTestAt(t, storeDir, wiring.WithLLMClient(client), wiring.WithUtilityCallsPolicy(llm.UtilityCallsDisabled))
		client.RegisterEager(t, h, compaction.WindowSourceExplicit, totalCalls+10)

		workspaceDir := t.TempDir()
		testutil.FailErr(t, "mkdir pkg", os.MkdirAll(filepath.Join(workspaceDir, "pkg"), 0o700))
		fillerLine := "// sustained explicit-window verification evidence line for host transcript accumulation\n"
		filler := strings.Repeat(fillerLine, 310)
		for i := 1; i <= readTurns; i++ {
			hiddenLine := ""
			if i == 1 {
				hiddenLine = fmt.Sprintf("const hiddenExplicitValue = %q\n", hiddenSentinel)
			}
			body := fmt.Sprintf("package largepkg\n\n// source: pkg/large%02d.go\nfunc ExplicitAnchor%02d() string { return \"explicit-%02d\" }\n%s%s", i, i, i, hiddenLine, filler)
			testutil.FailErr(t, fmt.Sprintf("write pkg/large%02d.go", i), os.WriteFile(filepath.Join(workspaceDir, "pkg", fmt.Sprintf("large%02d.go", i)), []byte(body), 0o600))
		}

		askMode := api.SessionModeAsk
		sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Mode: &askMode, ProviderID: client.providerID, Model: client.modelID}, workspaceDir)
		testutil.FailErr(t, "create session", err)

		ctx, cancel := context.WithTimeout(h.OwnerCtx(t, context.Background()), 120*time.Second)
		defer cancel()
		verifySessionAndPlannerBinding(t, ctx, h, sess.ID, client, compaction.WindowSourceExplicit)

		progressFn := func() int {
			mu.Lock()
			defer mu.Unlock()
			return coordCalls
		}
		submitPromptWithProgressWatchdog(t, ctx, h, sess.ID,
			"Inspect pkg/large01.go through pkg/large35.go in explicit 1M window mode and recall ExplicitAnchor01.",
			30*time.Second, progressFn)

		msgs := waitForAssistantTextWithProgress(t, ctx, h, sess.ID, "1M explicit in-workload sweep complete", 100*time.Second, 30*time.Second, progressFn)

		mu.Lock()
		observed := append([]ObservedWireAttempt(nil), attempts...)
		reads := totalCacheReads
		wireFinal := append([]byte(nil), finalTurnWire...)
		gotStep2Err := step2RecallErr
		mu.Unlock()
		verifyTwoStepRecallRecovery(t, "1m_explicit", msgs, wireFinal, hiddenSentinel, "large01.go", gotStep2Err)
		if reads == 0 {
			t.Fatal("1m_explicit expected warm prompt-cache reads")
		}
		testutil.FailErr(t, "1m_explicit in-workload send must exceed auto cap", verifyExplicitCellExceededAutoCap(observed, cfg.MaxLiveBudgetTokens))

		explicitLive := (1048576 * cfg.LiveBudgetPct) / 100
		manifest := AllowanceManifest{
			WorkloadID:   "implementation_long",
			WindowCellID: "1m_explicit",
			SendInventory: []ProducerOccurrenceAllowance{
				{
					Kind:                  modelcall.ProducerCoordinator,
					Purpose:               "turn",
					ExpectedAttempts:      totalCalls,
					ExpectedSends:         totalCalls,
					MaxInputTokensPerSend: explicitLive,
					BudgetSource:          "compaction.yaml",
				},
				{
					Kind:                  modelcall.ProducerSessionTitle,
					Purpose:               "session_title",
					ExpectedAttempts:      1,
					ExpectedSends:         1,
					MaxInputTokensPerSend: explicitLive,
					BudgetSource:          "route_residual_capacity",
				},
			},
		}
		rep := ReconcileObservedAttempts(manifest, observed, ReconcileOptions{
			AllowedRoutes:      []string{"/chat/completions"},
			AllowedRouteIDs:    []string{"pc03-impl-1m-route"},
			AllowedModels:      []string{"gpt-5.4"},
			EnforceExactCounts: true,
		})
		if len(rep.Violations) > 0 {
			t.Fatalf("1m_explicit reconciliation failed: %v", rep.Violations)
		}
	})
}

// TestPC03HostWorkloadWorkerFanout executes a real coordinator spawning 3
// distinct researcher workers (worker_a, worker_b, worker_c) via the host
// `task` tool + DrainPendingWorkerJobs, verifies distinct per-job file reads
// and hidden payloads, reconciles against an independently pre-declared
// manifest (EnforceExactCounts: true), and proves negative controls for a
// swapped worker result, an extra worker send, and per-job count skew.
func TestPC03HostWorkloadWorkerFanout(t *testing.T) {
	// Pre-declared independent expectations (NEVER copied from observed counts):
	// (1) dispatch 3 parallel repo-researcher workers, (2) wait(all_workers_idle)
	// on implement_park, (3) legitimate post-worker wake calling update_progress
	// to acknowledge all 3 durable worker results and close p1, (4) final closeout.
	const expectedCoordSends = 4
	const expectedWorkerSends = 6 // 3 workers × 2 turns each
	const expectedSendsPerJob = 2
	expectedHiddenByJob := map[string]string{
		"worker_a": "HIDDEN_WORKER_A_9101",
		"worker_b": "HIDDEN_WORKER_B_9202",
		"worker_c": "HIDDEN_WORKER_C_9303",
	}
	fanoutManifest := AllowanceManifest{
		WorkloadID:   "worker_fanout",
		WindowCellID: "131k_auto",
		SendInventory: []ProducerOccurrenceAllowance{
			{
				Kind:                  modelcall.ProducerCoordinator,
				Purpose:               "turn",
				ExpectedAttempts:      expectedCoordSends,
				ExpectedSends:         expectedCoordSends,
				MaxInputTokensPerSend: 131072,
				BudgetSource:          "compaction.yaml",
			},
			{
				Kind:                  modelcall.ProducerWorker,
				Purpose:               "turn",
				ExpectedAttempts:      expectedWorkerSends,
				ExpectedSends:         expectedWorkerSends,
				MaxInputTokensPerSend: 131072,
				BudgetSource:          "compaction.yaml",
			},
			{
				Kind:                  modelcall.ProducerSessionTitle,
				Purpose:               "session_title",
				ExpectedAttempts:      1,
				ExpectedSends:         1,
				MaxInputTokensPerSend: 131072,
				BudgetSource:          "route_residual_capacity",
			},
		},
	}

	runWorkerFanoutCapture := func(t *testing.T, faultMode string) (observed []ObservedWireAttempt, reads int, gotJobSends map[string]int, gotJobPayloads map[string]string, maxConcurrent int) {
		t.Helper()
		t0 := time.Date(2026, 12, 13, 16, 0, 0, 0, time.UTC)
		clk := promptcachesim.NewFakeClock(t0)
		sim := promptcachesim.NewSimulator(clk)
		counter := promptcachesim.NewFixtureCounter("pc03-host-worker-fanout-"+faultMode, func(s string) int { return max(1, len(s)/4) })
		oaiPolicy := providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheAutomaticPrefix}
		oaiProf := promptcachesim.ResolveProfile(oaiPolicy, promptcachesim.GrammarOpenAIChat, "gpt-5.4", promptcachesim.WithResidency(pc03OpenAIResidency()))

		var mu sync.Mutex
		coordCalls := 0
		totalCacheReads := 0
		jobSends := make(map[string]int)
		jobPayloads := make(map[string]string)
		var captured []ObservedWireAttempt
		inFlightDistinct := make(map[string]int)
		peakDistinctWorkers := 0
		firstOverlapSessionID := ""
		overlapAchieved := make(chan struct{})
		var overlapOnce sync.Once
		parkedOnWait := make(chan struct{})
		var parkedOnce sync.Once
		releaseHandlers := make(chan struct{})
		var releaseOnce sync.Once
		var harnessRef *wiring.Harness
		var parentSessID string
		ackHandlesCount := 0
		var missingWireAckHandles []string
		workloadCtx, workloadCancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer func() {
			parkedOnce.Do(func() { close(parkedOnWait) })
			releaseOnce.Do(func() { close(releaseHandlers) })
			workloadCancel()
		}()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			lid, prod, stepIdx, routeID, workerSessionID := extractRequestCorrelationWithSession(r)
			res, sErr := simulateOpenAIWireStrict(sim, raw, r.Header, oaiProf, counter, routeID, "pc03-wf-route", "gpt-5.4")
			if sErr != nil {
				http.Error(w, sErr.Error(), http.StatusBadRequest)
				return
			}
			sum := sha256.Sum256(raw)

			if prod == modelcall.ProducerWorker {
				if workerSessionID == "" {
					http.Error(w, "missing worker child SessionID in wire correlation", http.StatusBadRequest)
					return
				}
				shouldWait := false
				mu.Lock()
				inFlightDistinct[workerSessionID]++
				distinctCount := len(inFlightDistinct)
				if distinctCount > peakDistinctWorkers {
					peakDistinctWorkers = distinctCount
				}
				if distinctCount >= 2 {
					overlapOnce.Do(func() { close(overlapAchieved) })
				} else if faultMode == "" && firstOverlapSessionID == "" {
					firstOverlapSessionID = workerSessionID
					shouldWait = true
				}
				mu.Unlock()
				defer func() {
					mu.Lock()
					inFlightDistinct[workerSessionID]--
					if inFlightDistinct[workerSessionID] <= 0 {
						delete(inFlightDistinct, workerSessionID)
					}
					mu.Unlock()
				}()
				if shouldWait {
					// Synchronize deterministically on a second distinct worker arriving
					// concurrently; abort explicitly on context cancellation or cleanup.
					select {
					case <-overlapAchieved:
					case <-r.Context().Done():
						http.Error(w, "overlap barrier aborted: request context canceled before second distinct worker arrived", http.StatusRequestTimeout)
						return
					case <-workloadCtx.Done():
						http.Error(w, "overlap barrier aborted: workload deadline expired before second distinct worker arrived", http.StatusGatewayTimeout)
						return
					case <-releaseHandlers:
						http.Error(w, "overlap barrier aborted: cleanup released handler before overlap", http.StatusServiceUnavailable)
						return
					}
				}
			}

			mu.Lock()
			if prod == modelcall.ProducerCoordinator {
				coordCalls++
			}
			n := coordCalls
			if prod == modelcall.ProducerCoordinator || prod == modelcall.ProducerWorker {
				totalCacheReads += res.Bins.Read
			}
			captured = append(captured, ObservedWireAttempt{
				TransportID:  lid,
				Route:        r.URL.Path,
				RouteID:      routeID,
				Model:        res.Model,
				EndpointPath: r.URL.Path,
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
				switch n {
				case 1:
					taskA := wiring.TaskToolArgs(orchestration.ProfileRepoResearcher, "Inspect worker_a.go and report WorkerAnchorA.")
					taskA["name"] = "worker-a"
					taskB := wiring.TaskToolArgs(orchestration.ProfileRepoResearcher, "Inspect worker_b.go and report WorkerAnchorB.")
					taskB["name"] = "worker-b"
					taskC := wiring.TaskToolArgs(orchestration.ProfileRepoResearcher, "Inspect worker_c.go and report WorkerAnchorC.")
					taskC["name"] = "worker-c"
					writeOpenAIMultiToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_wf_%d", stepIdx), res, []openAIToolCallSpec{
						{ID: "call_wf_a", Name: "task", Args: taskA},
						{ID: "call_wf_b", Name: "task", Args: taskB},
						{ID: "call_wf_c", Name: "task", Args: taskC},
					}, "")
				case 2:
					writeOpenAIMultiToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_wf_%d", stepIdx), res, []openAIToolCallSpec{
						{
							ID:   "call_wf_wait_workers",
							Name: "wait",
							Args: map[string]any{
								"conditions": []any{map[string]any{"kind": "all_workers_idle"}},
							},
						},
					}, "")
				case 3:
					mu.Lock()
					hCur := harnessRef
					sCur := parentSessID
					mu.Unlock()
					var ackHandles []any
					var missingWire []string
					if hCur != nil && sCur != "" {
						unaccounted := hCur.Sessions.Manager.Coordinator.ProgressClosure.UnaccountedResults(sCur)
						seen := make(map[string]struct{}, len(unaccounted))
						ackHandles = make([]any, 0, len(unaccounted))
						for _, u := range unaccounted {
							hStr := strings.TrimSpace(u.Handle)
							if hStr == "" {
								continue
							}
							if _, dup := seen[hStr]; dup {
								continue
							}
							seen[hStr] = struct{}{}
							if !bytes.Contains(raw, []byte(hStr)) {
								missingWire = append(missingWire, hStr)
								continue
							}
							ackHandles = append(ackHandles, hStr)
						}
					}
					mu.Lock()
					ackHandlesCount = len(ackHandles)
					missingWireAckHandles = missingWire
					mu.Unlock()
					args := map[string]any{
						"update": []any{map[string]any{"id": "p1", "state": "done"}},
					}
					if len(ackHandles) > 0 {
						args["acknowledge_results"] = ackHandles
					}
					writeOpenAIMultiToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_wf_%d", stepIdx), res, []openAIToolCallSpec{
						{ID: "call_wf_progress_done", Name: "update_progress", Args: args},
					}, "")
				default:
					writeOpenAIMultiToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_wf_%d", stepIdx), res, nil, "Worker fanout complete across 3 distinct researcher workers.")
				}
			case modelcall.ProducerWorker:
				jobID, filePath, anchor, bErr := resolveWorkerBriefFromUserMessages(raw)
				if bErr != nil {
					http.Error(w, bErr.Error(), http.StatusBadRequest)
					return
				}
				mu.Lock()
				jobSends[jobID]++
				sendsForJob := jobSends[jobID]
				if cmdOut, ok := extractPairedWireToolResultContent(raw, "command"); ok {
					jobPayloads[jobID] = cmdOut
				}
				mu.Unlock()

				// Capture-boundary fault injection for negative controls.
				readPath := filePath
				if faultMode == "swap_ab" && jobID == "worker_a" {
					readPath = "worker_b.go"
				}
				if sendsForJob == 1 {
					writeOpenAIMultiToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_w_%s_%d", jobID, stepIdx), res, []openAIToolCallSpec{{
						ID:   fmt.Sprintf("call_w_%s_%d", jobID, stepIdx),
						Name: "command",
						Args: map[string]any{"command": "cat " + readPath},
					}}, "")
				} else if faultMode == "extra_worker_send" && jobID == "worker_a" && sendsForJob == 2 {
					writeOpenAIMultiToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_w_%s_extra_%d", jobID, stepIdx), res, []openAIToolCallSpec{{
						ID:   fmt.Sprintf("call_w_%s_extra_%d", jobID, stepIdx),
						Name: "command",
						Args: map[string]any{"command": "cat worker_extra.go"},
					}}, "")
				} else {
					select {
					case <-parkedOnWait:
					case <-r.Context().Done():
						http.Error(w, "worker completion barrier aborted: request context canceled", http.StatusRequestTimeout)
						return
					case <-workloadCtx.Done():
						http.Error(w, "worker completion barrier aborted: workload deadline expired", http.StatusGatewayTimeout)
						return
					case <-releaseHandlers:
						http.Error(w, "worker completion barrier aborted: cleanup released handler", http.StatusServiceUnavailable)
						return
					}
					brief := fmt.Sprintf("Inspected %s and verified %s.", filePath, anchor)
					writeOpenAIMultiToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_w_%s_%d", jobID, stepIdx), res, []openAIToolCallSpec{{
						ID:   fmt.Sprintf("call_w_%s_done_%d", jobID, stepIdx),
						Name: "complete_leg",
						Args: map[string]any{
							"leg_status":     "complete",
							"brief":          brief,
							"objectives_met": []string{"inspect " + filePath},
						},
					}}, "")
				}
			default:
				writeOpenAIMultiToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_u_%d", stepIdx), res, nil, "ok")
			}
		}))
		// Register srv.Close first so LIFO cleanup releases blocked handlers before srv.Close waits.
		t.Cleanup(srv.Close)
		t.Cleanup(func() {
			parkedOnce.Do(func() { close(parkedOnWait) })
			releaseOnce.Do(func() { close(releaseHandlers) })
			workloadCancel()
		})

		var h *wiring.Harness
		client := &re04ScreenedLoopbackClient{
			loopbackURL:  srv.URL,
			policy:       oaiPolicy,
			providerID:   "pc03-wf-route",
			modelID:      "gpt-5.4",
			windowTokens: 131072,
			bootID:       "wf-" + faultMode + "-boot1",
			registryFn: func() *llm.Registry {
				if h == nil || h.Sessions == nil || h.Sessions.Manager == nil {
					return nil
				}
				return h.Sessions.Manager.Coordinator.Model.LLMService.Registry
			},
		}
		h = wiring.BuildForTest(t, wiring.WithLLMClient(client), wiring.WithUtilityCallsPolicy(llm.UtilityCallsDisabled))
		client.RegisterEager(t, h, compaction.WindowSourceAuto, 30)
		h.Start(t)

		workspaceDir := t.TempDir()
		testutil.FailErr(t, "write worker_a.go", os.WriteFile(filepath.Join(workspaceDir, "worker_a.go"), []byte("package wf\n\nfunc WorkerAnchorA() string { return \"HIDDEN_WORKER_A_9101\" }\n"), 0o600))
		testutil.FailErr(t, "write worker_b.go", os.WriteFile(filepath.Join(workspaceDir, "worker_b.go"), []byte("package wf\n\nfunc WorkerAnchorB() string { return \"HIDDEN_WORKER_B_9202\" }\n"), 0o600))
		testutil.FailErr(t, "write worker_c.go", os.WriteFile(filepath.Join(workspaceDir, "worker_c.go"), []byte("package wf\n\nfunc WorkerAnchorC() string { return \"HIDDEN_WORKER_C_9303\" }\n"), 0o600))
		testutil.FailErr(t, "write worker_extra.go", os.WriteFile(filepath.Join(workspaceDir, "worker_extra.go"), []byte("package wf\n\nfunc WorkerExtra() string { return \"extra\" }\n"), 0o600))

		// Use explicit Agent mode + Build posture because Ask mode omits the
		// `task` tool from the coordinator surface (causing peak=0 fanout).
		agentMode := api.SessionModeAgent
		sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{
			Mode:       &agentMode,
			Posture:    api.SessionPostureBuild,
			ProviderID: client.providerID,
			Model:      client.modelID,
		}, workspaceDir)
		testutil.FailErr(t, "create build session", err)
		mu.Lock()
		harnessRef = h
		parentSessID = sess.ID
		mu.Unlock()

		ctx := h.OwnerCtx(t, workloadCtx)
		h.SeedProgress(t, ctx, sess.ID)
		verifySessionAndPlannerBinding(t, ctx, h, sess.ID, client, compaction.WindowSourceAuto)
		_, err = h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "Fan out 3 parallel researcher workers to inspect worker_a.go, worker_b.go, and worker_c.go.")
		testutil.FailErr(t, "submit worker fanout prompt", err)

		// Drain with 3 concurrent drainer goroutines so the 3 queued workers overlap in-flight.
		var drainWG sync.WaitGroup
		drainErrs := make([]error, 3)
		for i := 0; i < 3; i++ {
			drainWG.Add(1)
			go func(idx int) {
				defer drainWG.Done()
				drainErrs[idx] = wiring.DrainPendingWorkerJobs(ctx, h, sess.ProjectID, sess.ID)
			}(i)
		}
		t.Cleanup(func() {
			parkedOnce.Do(func() { close(parkedOnWait) })
			releaseOnce.Do(func() { close(releaseHandlers) })
			workloadCancel()
			drainWG.Wait()
		})

		// Prove the coordinator parked on wait(all_workers_idle) BEFORE releasing
		// worker completion, while workers remain in flight. Under host-owned sleep
		// (SleepMoverHost / loopwake.UserTurnContinues in turn_lifecycle.go:142-145),
		// the user turn stays open so SessionStatus remains SessionStatusBusy until
		// the post-wake turn closes out.
		loop := h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop()
		wfDiag := func(phase string) string {
			mu.Lock()
			cCalls := coordCalls
			mu.Unlock()
			sleeping := loop.Waits.IsSleeping(sess.ID)
			triggers := loop.Waits.Triggers(sess.ID)
			pendingWakes := loop.Nudges.HasPendingLoopWakes(sess.ID)
			promptActive := loop.Admission.PromptExecutionActive(sess.ID)
			turnActive := loop.Turns.Active(sess.ID)
			unacc := len(h.Sessions.Manager.Coordinator.ProgressClosure.UnaccountedResults(sess.ID))
			sessStatus := "<err>"
			if gs, gErr := h.Store.Sessions.Get(context.Background(), sess.ID); gErr == nil && gs != nil {
				sessStatus = string(gs.Status)
			}
			waitOutcome := "<none>"
			if ms, mErr := h.Store.Transcript.GetMessages(context.Background(), sess.ID); mErr == nil {
				for _, m := range ms {
					if m.ToolResult != nil && m.ToolResult.Tool == "wait" {
						waitOutcome = string(m.ToolResult.Outcome)
					}
				}
			}
			return fmt.Sprintf("phase=%s sleeping=%v triggers=%v pending_wakes=%v prompt_active=%v turn_active=%v status=%s coord_calls=%d wait_outcome=%s unaccounted=%d", phase, sleeping, triggers, pendingWakes, promptActive, turnActive, sessStatus, cCalls, waitOutcome, unacc)
		}
		testutil.WaitFor(t, "worker_fanout coordinator parked on wait", func() bool {
			if err := ctx.Err(); err != nil {
				t.Fatalf("worker_fanout coordinator parked on wait: context terminated (%v) [%s]", err, wfDiag("park"))
			}
			if loop.Admission.PromptExecutionActive(sess.ID) || loop.Turns.Active(sess.ID) {
				return false
			}
			if !loop.Waits.IsSleeping(sess.ID) || !slices.Contains(loop.Waits.Triggers(sess.ID), loopwake.WaitTriggerAllWorkersIdle) {
				return false
			}
			var armedLeases int
			if qErr := h.DB.QueryRowContext(ctx, "SELECT count(*) FROM wait_leases WHERE session_id = ? AND status = 'armed'", sess.ID).Scan(&armedLeases); qErr != nil {
				t.Fatalf("worker_fanout coordinator parked on wait: query armed wait_leases failed (%v) [%s]", qErr, wfDiag("park"))
			}
			if armedLeases != 1 {
				return false
			}
			gotSess, sErr := h.Store.Sessions.Get(ctx, sess.ID)
			if sErr != nil {
				t.Fatalf("worker_fanout coordinator parked on wait: read session failed (%v) [%s]", sErr, wfDiag("park"))
			}
			if gotSess == nil || gotSess.Status != api.SessionStatusBusy {
				return false
			}
			tMsgs, mErr := h.Store.Transcript.GetMessages(ctx, sess.ID)
			if mErr != nil {
				t.Fatalf("worker_fanout coordinator parked on wait: read transcript failed (%v) [%s]", mErr, wfDiag("park"))
			}
			for _, m := range tMsgs {
				if m.ToolResult != nil && m.ToolResult.Tool == "wait" && m.ToolResult.Outcome == api.ToolResultOutcomeCompleted {
					return true
				}
			}
			return false
		})
		var completedBeforeRelease int
		testutil.FailErr(t, "worker_fanout query completed worker jobs before release",
			h.DB.QueryRowContext(ctx, "SELECT count(*) FROM worker_jobs WHERE parent_session_id = ? AND status = 'complete'", sess.ID).Scan(&completedBeforeRelease))
		if completedBeforeRelease != 0 {
			t.Fatalf("worker_fanout expected 0 completed worker jobs before releasing wait park barrier, got %d", completedBeforeRelease)
		}
		mu.Lock()
		coordBeforeRelease := coordCalls
		mu.Unlock()
		if coordBeforeRelease != 2 {
			t.Fatalf("worker_fanout expected exactly 2 coordinator sends before releasing wait park barrier, got %d", coordBeforeRelease)
		}
		parkedOnce.Do(func() { close(parkedOnWait) })

		drainWG.Wait()
		for i, dErr := range drainErrs {
			if dErr != nil {
				mu.Lock()
				prodCounts := make(map[modelcall.SessionProducerKind]int)
				for _, a := range captured {
					prodCounts[a.ProducerKind]++
				}
				gotPeak := peakDistinctWorkers
				mu.Unlock()
				var jobStates []string
				rows, qErr := h.DB.QueryContext(context.Background(),
					"SELECT status, count(*) FROM worker_jobs WHERE parent_session_id = ? GROUP BY status ORDER BY status", sess.ID)
				if qErr == nil {
					for rows.Next() {
						var st string
						var cnt int
						if rows.Scan(&st, &cnt) == nil {
							jobStates = append(jobStates, fmt.Sprintf("%s=%d", st, cnt))
						}
					}
					_ = rows.Close()
				}
				t.Fatalf("DrainPendingWorkerJobs[%d]: %v (peak=%d producers=%v job_states=%v)",
					i, dErr, gotPeak, prodCounts, jobStates)
			}
		}
		waitForAssistantText(t, ctx, h, sess.ID, "Worker fanout complete", 30*time.Second)
		// After a host wake turn settles cleanly, OnTurnComplete parks in
		// awaiting-user sleep (SleepMoverUser, wait_lifecycle.go:161-173) and sets
		// SessionStatusIdle. Verify the full idle-gate quiescence contract
		// (session_quiescence.go) plus zero worker-wait trigger and zero unaccounted results.
		testutil.WaitFor(t, "worker_fanout coordinator quiescent after wake closeout", func() bool {
			if err := ctx.Err(); err != nil {
				t.Fatalf("worker_fanout coordinator quiescent after wake closeout: context terminated (%v) [%s]", err, wfDiag("quiesce"))
			}
			if loop.Admission.PromptExecutionActive(sess.ID) || loop.Nudges.HasPendingLoopWakes(sess.ID) || loop.Turns.Active(sess.ID) {
				return false
			}
			if len(loop.Waits.Triggers(sess.ID)) != 0 {
				return false
			}
			var outstandingLeases int
			if qErr := h.DB.QueryRowContext(ctx,
				"SELECT count(*) FROM wait_leases WHERE session_id = ? AND (status = 'armed' OR (worker_job_id IS NULL AND status IN ('resolved', 'timed_out') AND resume_delivered_at IS NULL))",
				sess.ID,
			).Scan(&outstandingLeases); qErr != nil {
				t.Fatalf("worker_fanout coordinator quiescent after wake closeout: query wait_leases failed (%v) [%s]", qErr, wfDiag("quiesce"))
			}
			if outstandingLeases != 0 {
				return false
			}
			if len(h.Sessions.Manager.Coordinator.ProgressClosure.UnaccountedResults(sess.ID)) != 0 {
				return false
			}
			gotSess, sErr := h.Store.Sessions.Get(ctx, sess.ID)
			if sErr != nil {
				t.Fatalf("worker_fanout coordinator quiescent after wake closeout: read session failed (%v) [%s]", sErr, wfDiag("quiesce"))
			}
			if gotSess == nil || gotSess.Status != api.SessionStatusIdle {
				return false
			}
			unlock, free := h.Sessions.Manager.Runner.Execution.TryIdleMutation(sess.ID)
			if !free {
				return false
			}
			unlock()
			return true
		})

		mu.Lock()
		observed = append([]ObservedWireAttempt(nil), captured...)
		reads = totalCacheReads
		gotAckHandles := ackHandlesCount
		gotMissingWire := append([]string(nil), missingWireAckHandles...)
		gotJobSends = make(map[string]int, len(jobSends))
		for k, v := range jobSends {
			gotJobSends[k] = v
		}
		gotJobPayloads = make(map[string]string, len(jobPayloads))
		for k, v := range jobPayloads {
			gotJobPayloads[k] = v
		}
		peak := peakDistinctWorkers
		mu.Unlock()
		if faultMode == "" {
			if len(gotMissingWire) > 0 {
				t.Fatalf("worker_fanout call 3 provider wire input missing worker acknowledgement handle(s): %v", gotMissingWire)
			}
			if gotAckHandles != 3 {
				t.Fatalf("worker_fanout expected update_progress on wake turn to acknowledge 3 distinct wire-visible worker results, got %d", gotAckHandles)
			}
			if tMsgs, mErr := h.Store.Transcript.GetMessages(ctx, sess.ID); mErr == nil {
				for _, m := range tMsgs {
					if m.ToolResult != nil && m.ToolResult.Outcome == api.ToolResultOutcomeRejected {
						t.Fatalf("worker_fanout unexpected rejected tool result %q", m.ToolResult.Tool)
					}
					if m.Kind == api.MessageKindCloseoutBlocked {
						t.Fatalf("worker_fanout unexpected closeout_blocked message (signal=%q)", m.HostSignalID)
					}
					if m.Kind == api.MessageKindCoordinatorGuidance {
						if _, _, repair := api.ParseHostSignal(m.HostSignalID); repair != nil {
							t.Fatalf("worker_fanout unexpected coordinator guidance rejection (code=%q signal=%q)", repair.Code, m.HostSignalID)
						}
					}
				}
			} else {
				testutil.FailErr(t, "worker_fanout read transcript for rejection check", mErr)
			}
			var completedJobs, totalJobs int
			testutil.FailErr(t, "worker_fanout query total jobs",
				h.DB.QueryRowContext(ctx, "SELECT count(*) FROM worker_jobs WHERE parent_session_id = ?", sess.ID).Scan(&totalJobs))
			testutil.FailErr(t, "worker_fanout query completed jobs",
				h.DB.QueryRowContext(ctx, "SELECT count(*) FROM worker_jobs WHERE parent_session_id = ? AND status = 'complete'", sess.ID).Scan(&completedJobs))
			if totalJobs != 3 || completedJobs != 3 {
				t.Fatalf("worker_fanout durable worker_jobs = %d/%d complete, want 3/3", completedJobs, totalJobs)
			}
			select {
			case <-overlapAchieved:
			default:
				var workerRows, jobRows int
				_ = h.DB.QueryRowContext(ctx, "SELECT count(*) FROM workers WHERE session_id = ?", sess.ID).Scan(&workerRows)
				_ = h.DB.QueryRowContext(ctx, "SELECT count(*) FROM worker_jobs WHERE parent_session_id = ?", sess.ID).Scan(&jobRows)
				t.Fatalf("worker_fanout overlap barrier was never closed by a second distinct worker (peak=%d workers=%d worker_jobs=%d attempts=%d)",
					peak, workerRows, jobRows, len(observed))
			}
		}
		return observed, reads, gotJobSends, gotJobPayloads, peak
	}

	// 1. Positive control: distinct payloads, concurrent worker overlap
	// (>= 2 in-flight), and exact pre-declared counts.
	observed, reads, gotJobSends, gotJobPayloads, peak := runWorkerFanoutCapture(t, "")
	if reads == 0 {
		t.Fatal("worker_fanout expected warm prompt-cache reads")
	}
	if peak < 2 {
		t.Fatalf("worker_fanout expected true concurrent worker overlap (peak >= 2), got %d", peak)
	}
	testutil.FailErr(t, "verify distinct worker payloads and per-job send counts",
		verifyWorkerFanoutResults(gotJobSends, gotJobPayloads, expectedSendsPerJob, expectedHiddenByJob))

	rep := ReconcileObservedAttempts(fanoutManifest, observed, ReconcileOptions{
		AllowedRoutes:      []string{"/chat/completions"},
		AllowedRouteIDs:    []string{"pc03-wf-route"},
		AllowedModels:      []string{"gpt-5.4"},
		EnforceExactCounts: true,
	})
	if len(rep.Violations) > 0 {
		t.Fatalf("worker_fanout reconciliation against pre-declared manifest failed: %v", rep.Violations)
	}

	// 2. Capture-boundary negative control (a): swapped worker_a -> worker_b.go
	// read fails verification.
	_, _, swapSends, swapPayloads, _ := runWorkerFanoutCapture(t, "swap_ab")
	if err := verifyWorkerFanoutResults(swapSends, swapPayloads, expectedSendsPerJob, expectedHiddenByJob); err == nil || !strings.Contains(err.Error(), "swapped/mismatched payload") {
		t.Fatalf("expected capture-boundary swapped worker payload rejection, got %v", err)
	}

	// 3. Capture-boundary negative control (b): real extra worker_a send (7 > 6)
	// fails both per-job check and EnforceExactCounts.
	extraObs, _, extraSends, extraPayloads, _ := runWorkerFanoutCapture(t, "extra_worker_send")
	if err := verifyWorkerFanoutResults(extraSends, extraPayloads, expectedSendsPerJob, expectedHiddenByJob); err == nil || !strings.Contains(err.Error(), "worker job send count mismatch") {
		t.Fatalf("expected capture-boundary per-job send count mismatch, got %v", err)
	}
	extraRep := ReconcileObservedAttempts(fanoutManifest, extraObs, ReconcileOptions{
		AllowedRoutes:      []string{"/chat/completions"},
		EnforceExactCounts: true,
	})
	if !strings.Contains(strings.Join(extraRep.Violations, "\n"), "producer worker: extra logical sends (7 > expected 6)") {
		t.Fatalf("expected capture-boundary extra worker send violation (7 > 6), got %v", extraRep.Violations)
	}

	// 4. Deterministic per-job count skew check (3+1+2 = 6 aggregate) MUST fail
	// with deterministic category regardless of map order.
	skewedSends := map[string]int{"worker_a": 3, "worker_b": 1, "worker_c": 2}
	if err := verifyWorkerFanoutResults(skewedSends, gotJobPayloads, expectedSendsPerJob, expectedHiddenByJob); err == nil || !strings.Contains(err.Error(), "worker job send count mismatch") {
		t.Fatalf("expected deterministic worker job send count mismatch on aggregate-preserving skew, got %v", err)
	}
}

// TestPC03HostWorkloadRestartMidSessionAt150 executes a real 300-call session
// split across a full service and SQLite store restart at call 150 using
// wiring.BuildForTestAt on a shared storeDir while keeping the resident
// promptcachesim.Simulator warm:
//   - Boot 1 executes calls 1..150 (149 real reads + checkpoint answer) and shuts down.
//   - Boot 2 reopens the same SQLite store, verifies the VERY FIRST eligible
//     post-boot dispatch (call 151) hits the retained warm prefix (Read > 0),
//     executes calls 151..300 including Completed `recall` recovery of Boot 1's
//     hidden sentinel (absent from prompts/queries/checkpoints), and reconciles
//     exact 300 sends.
func TestPC03HostWorkloadRestartMidSessionAt150(t *testing.T) {
	const restartCall = 150
	const totalCalls = 300
	const hiddenSentinel = "HIDDEN_SENTINEL_RESTART_8391"

	t0 := time.Date(2026, 12, 13, 17, 0, 0, 0, time.UTC)
	clk := promptcachesim.NewFakeClock(t0)
	sim := promptcachesim.NewSimulator(clk)
	counter := promptcachesim.NewFixtureCounter("pc03-host-restart-150", func(s string) int { return max(1, len(s)/4) })
	oaiPolicy := providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheAutomaticPrefix}
	oaiProf := promptcachesim.ResolveProfile(oaiPolicy, promptcachesim.GrammarOpenAIChat, "gpt-5.4", promptcachesim.WithResidency(pc03OpenAIResidency()))

	var mu sync.Mutex
	coordCalls := 0
	firstPostRestartRead := 0
	var step2RecallErr string
	var finalTurnWire []byte
	var attempts []ObservedWireAttempt

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		lid, prod, stepIdx, routeID := extractRequestCorrelation(r)
		res, sErr := simulateOpenAIWireStrict(sim, raw, r.Header, oaiProf, counter, routeID, "pc03-r150-route", "gpt-5.4")
		if sErr != nil {
			http.Error(w, sErr.Error(), http.StatusBadRequest)
			return
		}
		sum := sha256.Sum256(raw)

		mu.Lock()
		if prod == modelcall.ProducerCoordinator {
			coordCalls++
			if coordCalls == totalCalls {
				finalTurnWire = append([]byte(nil), raw...)
			}
		}
		n := coordCalls
		if prod == modelcall.ProducerCoordinator && n == restartCall+1 {
			firstPostRestartRead = res.Bins.Read
		}
		attempts = append(attempts, ObservedWireAttempt{
			TransportID:  lid,
			Route:        r.URL.Path,
			RouteID:      routeID,
			Model:        res.Model,
			EndpointPath: r.URL.Path,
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
			writeOpenAIMultiToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_r150_%03d", stepIdx), res, nil, "ok")
		case n < restartCall:
			writeOpenAIMultiToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_r150_%03d", stepIdx), res, []openAIToolCallSpec{{
				ID:   fmt.Sprintf("call_r150_%03d", n),
				Name: "command",
				Args: map[string]any{"command": fmt.Sprintf("cat pkg/mod%03d.go", n)},
			}}, "")
		case n == restartCall:
			// Checkpoint intentionally omits hiddenSentinel so only Boot 1's mod001.go tool result holds it.
			writeOpenAIMultiToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_r150_%03d", stepIdx), res, nil, "Pre-restart checkpoint at call 150 persisted.")
		case n < totalCalls-2:
			writeOpenAIMultiToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_r150_%03d", stepIdx), res, []openAIToolCallSpec{{
				ID:   fmt.Sprintf("call_r150_%03d", n),
				Name: "command",
				Args: map[string]any{"command": fmt.Sprintf("cat pkg/mod%03d.go", n)},
			}}, "")
		case n == totalCalls-2:
			writeOpenAIMultiToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_r150_%03d", stepIdx), res, []openAIToolCallSpec{{
				ID:   fmt.Sprintf("call_r150_recall_idx_%03d", n),
				Name: "recall",
				Args: map[string]any{
					"history": map[string]any{
						"through_ord": 900,
						"search":      "RestartAnchor001",
					},
				},
			}}, "")
		case n == totalCalls-1:
			msgID, sourceSeq, tErr := extractRecallToolTarget(raw)
			if tErr != nil {
				mu.Lock()
				step2RecallErr = tErr.Error()
				mu.Unlock()
				http.Error(w, tErr.Error(), http.StatusBadRequest)
				return
			}
			writeOpenAIMultiToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_r150_%03d", stepIdx), res, []openAIToolCallSpec{{
				ID:   fmt.Sprintf("call_r150_recall_rec_%03d", n),
				Name: "recall",
				Args: map[string]any{
					"history": map[string]any{
						"through_ord": 900,
						"message_id":  msgID,
						"source_seq":  sourceSeq,
						"format":      "record",
						"body_runes":  4096,
					},
				},
			}}, "")
		default:
			writeOpenAIMultiToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_r150_%03d", stepIdx), res, nil, "Post-restart 300-call session complete.")
		}
	}))
	t.Cleanup(srv.Close)

	storeDir := t.TempDir()
	wiring.CleanupBundledRuntime(t, filepath.Join(storeDir, "config"))
	workspaceDir := t.TempDir()
	testutil.FailErr(t, "mkdir pkg", os.MkdirAll(filepath.Join(workspaceDir, "pkg"), 0o700))
	for i := 1; i < totalCalls-2; i++ {
		hiddenLine := ""
		if i == 1 {
			hiddenLine = fmt.Sprintf("const hiddenRestartValue = %q\n", hiddenSentinel)
		}
		body := fmt.Sprintf("package restartpkg\n\n// source: pkg/mod%03d.go\nfunc RestartAnchor%03d() string { return \"restart-%03d\" }\n%s", i, i, i, hiddenLine)
		testutil.FailErr(t, fmt.Sprintf("write pkg/mod%03d.go", i), os.WriteFile(filepath.Join(workspaceDir, "pkg", fmt.Sprintf("mod%03d.go", i)), []byte(body), 0o600))
	}

	var sessID string
	boot1OK := false

	// Boot 1: calls 1..150, then shut down ServeApp cleanly.
	t.Run("boot_1_calls_1_to_150", func(t *testing.T) {
		var h1 *wiring.Harness
		client1 := &re04ScreenedLoopbackClient{
			loopbackURL:  srv.URL,
			policy:       oaiPolicy,
			providerID:   "pc03-r150-route",
			modelID:      "gpt-5.4",
			windowTokens: 131072,
			bootID:       "r150-boot1",
			registryFn: func() *llm.Registry {
				if h1 == nil || h1.Sessions == nil || h1.Sessions.Manager == nil {
					return nil
				}
				return h1.Sessions.Manager.Coordinator.Model.LLMService.Registry
			},
		}
		h1 = wiring.BuildForTestAt(t, storeDir, wiring.WithLLMClient(client1), wiring.WithUtilityCallsPolicy(llm.UtilityCallsDisabled))
		client1.RegisterEager(t, h1, compaction.WindowSourceAuto, totalCalls+10)

		askMode := api.SessionModeAsk
		sess, err := h1.CreateHarnessSession(t, api.CreateSessionRequest{Mode: &askMode, ProviderID: client1.providerID, Model: client1.modelID}, workspaceDir)
		testutil.FailErr(t, "create session", err)
		sessID = sess.ID

		ctx, cancel := context.WithTimeout(h1.OwnerCtx(t, context.Background()), 4*time.Minute)
		defer cancel()
		verifySessionAndPlannerBinding(t, ctx, h1, sessID, client1, compaction.WindowSourceAuto)
		boot1Progress := func() int {
			mu.Lock()
			defer mu.Unlock()
			return coordCalls
		}
		submitPromptWithProgressWatchdog(t, ctx, h1, sessID,
			"Inspect modules 001..149 and checkpoint at call 150.",
			30*time.Second, boot1Progress)

		waitForAssistantTextWithProgress(t, ctx, h1, sessID, "Pre-restart checkpoint at call 150", 3*time.Minute, 30*time.Second, boot1Progress)
		mu.Lock()
		gotBoot1 := coordCalls
		mu.Unlock()
		if gotBoot1 != restartCall {
			t.Fatalf("boot 1 coordinator calls = %d, want %d", gotBoot1, restartCall)
		}
		boot1OK = true
	})
	if !boot1OK || sessID == "" {
		t.Fatal("aborting boot 2: boot 1 failed")
	}

	// Boot 2: fresh ServeApp on the same storeDir while provider cache simulator remains warm.
	var h2 *wiring.Harness
	client2 := &re04ScreenedLoopbackClient{
		loopbackURL:  srv.URL,
		policy:       oaiPolicy,
		providerID:   "pc03-r150-route",
		modelID:      "gpt-5.4",
		windowTokens: 131072,
		bootID:       "r150-boot2",
		registryFn: func() *llm.Registry {
			if h2 == nil || h2.Sessions == nil || h2.Sessions.Manager == nil {
				return nil
			}
			return h2.Sessions.Manager.Coordinator.Model.LLMService.Registry
		},
	}
	h2 = wiring.BuildForTestAt(t, storeDir, wiring.WithLLMClient(client2), wiring.WithUtilityCallsPolicy(llm.UtilityCallsDisabled))
	client2.RegisterEager(t, h2, compaction.WindowSourceAuto, totalCalls+10)

	ctx, cancel := context.WithTimeout(h2.OwnerCtx(t, context.Background()), 4*time.Minute)
	defer cancel()

	reopened := verifySessionAndPlannerBinding(t, ctx, h2, sessID, client2, compaction.WindowSourceAuto)
	if reopened.ID != sessID {
		t.Fatalf("reopened session ID = %q, want %q", reopened.ID, sessID)
	}

	boot2Progress := func() int {
		mu.Lock()
		defer mu.Unlock()
		return coordCalls
	}
	submitPromptWithProgressWatchdog(t, ctx, h2, sessID,
		"Continue after restart at call 150, inspect modules 151..297, and recall RestartAnchor001.",
		30*time.Second, boot2Progress)

	msgs := waitForAssistantTextWithProgress(t, ctx, h2, sessID, "Post-restart 300-call session complete", 3*time.Minute, 30*time.Second, boot2Progress)

	mu.Lock()
	observed := append([]ObservedWireAttempt(nil), attempts...)
	firstReadAfterRestart := firstPostRestartRead
	wireFinal := append([]byte(nil), finalTurnWire...)
	gotStep2Err := step2RecallErr
	mu.Unlock()
	verifyTwoStepRecallRecovery(t, "restart_mid_session", msgs, wireFinal, hiddenSentinel, "mod001.go", gotStep2Err)

	if firstReadAfterRestart == 0 {
		t.Fatal("restart_mid_session expected the VERY FIRST post-boot dispatch (call 151) to hit the retained warm provider cache prefix")
	}

	manifest := AllowanceManifest{
		WorkloadID:   "restart_mid_session",
		WindowCellID: "131k_auto",
		SendInventory: []ProducerOccurrenceAllowance{
			{
				Kind:                  modelcall.ProducerCoordinator,
				Purpose:               "turn",
				ExpectedAttempts:      totalCalls,
				ExpectedSends:         totalCalls,
				MaxInputTokensPerSend: 131072,
				BudgetSource:          "compaction.yaml",
			},
			{
				Kind:                  modelcall.ProducerSessionTitle,
				Purpose:               "session_title",
				ExpectedAttempts:      1,
				ExpectedSends:         1,
				MaxInputTokensPerSend: 131072,
				BudgetSource:          "route_residual_capacity",
			},
		},
	}
	rep := ReconcileObservedAttempts(manifest, observed, ReconcileOptions{
		AllowedRoutes:      []string{"/chat/completions"},
		AllowedRouteIDs:    []string{"pc03-r150-route"},
		AllowedModels:      []string{"gpt-5.4"},
		EnforceExactCounts: true,
	})
	if len(rep.Violations) > 0 {
		t.Fatalf("restart_mid_session 300-call reconciliation failed (%d attempts): %v", len(observed), rep.Violations)
	}
}
