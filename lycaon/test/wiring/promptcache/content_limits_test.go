package promptcache

import (
	"context"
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
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/limits"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/zstdcodec"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/promptcachesim"
	"github.com/lycaon/lycaon/test/wiring"
)

type stubContextLookup map[llm.ModelRef]int

func (s stubContextLookup) ContextLength(provider, model string) int {
	return s[llm.ModelRef{ProviderID: provider, Model: model}]
}

type stubSettingsProvider struct {
	lim settings.SessionLimits
}

func (s stubSettingsProvider) SessionLimits(string) settings.SessionLimits { return s.lim }

type capturedAnthropicSend struct {
	LogicalID    string
	AttemptIndex int
	ProducerKind modelcall.SessionProducerKind
	StepIndex    int
	Model        string
	RawBody      []byte
	Bins         promptcachesim.BillingBins
}

// extractAnthropicToolResultBlocks decodes an actual Anthropic Messages wire
// body and collects every text block belonging to toolUseID (handling both
// string content and repeated array content blocks).
func extractAnthropicToolResultBlocks(t *testing.T, rawBody []byte, toolUseID string) []string {
	t.Helper()
	var req struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	testutil.FailErr(t, "unmarshal anthropic wire body", json.Unmarshal(rawBody, &req))
	var blocks []string
	for _, msg := range req.Messages {
		var parts []struct {
			Type      string          `json:"type"`
			ToolUseID string          `json:"tool_use_id"`
			Content   json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(msg.Content, &parts); err != nil {
			continue
		}
		for _, part := range parts {
			if part.Type != "tool_result" || part.ToolUseID != toolUseID {
				continue
			}
			var asStr string
			if err := json.Unmarshal(part.Content, &asStr); err == nil {
				blocks = append(blocks, asStr)
				continue
			}
			var nested []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			if err := json.Unmarshal(part.Content, &nested); err == nil {
				for _, n := range nested {
					if n.Type == "text" {
						blocks = append(blocks, n.Text)
					}
				}
			}
		}
	}
	return blocks
}

func extractSpillRelPath(content string) string {
	prefix := tooloutput.ToolOutputSpillDir + "/"
	idx := strings.Index(content, prefix)
	if idx < 0 {
		return ""
	}
	rest := content[idx:]
	end := strings.IndexAny(rest, " \t\r\n\"'`;,)(")
	if end < 0 {
		return rest
	}
	return rest[:end]
}

func TestPC10Decision007WindowDerivationAutoAndExplicit(t *testing.T) {
	windows := modelinfo.DefaultModelContextWindows()
	cases := []struct {
		name              string
		trueWindow        int
		mode              string
		wantSessionWindow int
		wantToolResultCap int
		wantWorkerSummary int
		wantLoopCycles    int
	}{
		{"32k_auto", 32768, compaction.WindowSourceAuto, 24576, 65536, 2048, 32},
		{"32k_explicit", 32768, compaction.WindowSourceExplicit, 32768, 65536, 2048, 32},
		{"131k_auto", 131072, compaction.WindowSourceAuto, 98304, 262144, 8192, 128},
		{"131k_explicit", 131072, compaction.WindowSourceExplicit, 131072, 262144, 8192, 128},
		{"262k_auto", 262144, compaction.WindowSourceAuto, 196608, 524288, 16384, 256},
		{"262k_explicit", 262144, compaction.WindowSourceExplicit, 262144, 524288, 16384, 256},
		{"1m_auto", 1048576, compaction.WindowSourceAuto, 196608, 524288, 16384, 1024},
		{"1m_explicit", 1048576, compaction.WindowSourceExplicit, 1048576, 524288, 16384, 1024},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := compaction.DefaultCompactionConfig()
			cfg.WindowSource = tc.mode
			if tc.mode == compaction.WindowSourceExplicit {
				cfg.ModelContextWindow = tc.trueWindow
			}
			policy := llm.ModelPolicy{Coordinator: llm.ModelRef{ProviderID: "p", Model: "m"}}
			lookup := stubContextLookup{{ProviderID: "p", Model: "m"}: tc.trueWindow}

			// Absent/zero overrides derive exact Decision 007 ceilings.
			out, derived, err := llm.ApplyLiveBudget(cfg, policy, lookup, windows)
			testutil.FailErr(t, "ApplyLiveBudget zero override", err)
			if out.ModelContextWindow != tc.wantSessionWindow {
				t.Fatalf("session window = %d want %d", out.ModelContextWindow, tc.wantSessionWindow)
			}
			if derived.MaxToolResultBytes != tc.wantToolResultCap {
				t.Fatalf("MaxToolResultBytes = %d want %d", derived.MaxToolResultBytes, tc.wantToolResultCap)
			}
			if derived.MaxWorkerSummaryChars != tc.wantWorkerSummary || out.MaxWorkerSummaryChars != tc.wantWorkerSummary {
				t.Fatalf("MaxWorkerSummaryChars = %d (out=%d) want %d", derived.MaxWorkerSummaryChars, out.MaxWorkerSummaryChars, tc.wantWorkerSummary)
			}
			if derived.MaxCoordinatorLoopCycles != tc.wantLoopCycles {
				t.Fatalf("MaxCoordinatorLoopCycles = %d want %d", derived.MaxCoordinatorLoopCycles, tc.wantLoopCycles)
			}

			// Positive override ABOVE derived ceiling is capped without mutating stored preference.
			cfgAbove := cfg
			cfgAbove.MaxWorkerSummaryChars = tc.wantWorkerSummary + 50000
			outAbove, _, err := llm.ApplyLiveBudget(cfgAbove, policy, lookup, windows)
			testutil.FailErr(t, "ApplyLiveBudget above ceiling", err)
			if outAbove.MaxWorkerSummaryChars != tc.wantWorkerSummary {
				t.Fatalf("above-ceiling summary = %d want %d", outAbove.MaxWorkerSummaryChars, tc.wantWorkerSummary)
			}
			if cfgAbove.MaxWorkerSummaryChars != tc.wantWorkerSummary+50000 {
				t.Fatal("stored worker summary preference was mutated")
			}

			// Positive override BELOW derived ceiling remains effective.
			smallerSummary := max(1, tc.wantWorkerSummary-100)
			cfgBelow := cfg
			cfgBelow.MaxWorkerSummaryChars = smallerSummary
			outBelow, _, err := llm.ApplyLiveBudget(cfgBelow, policy, lookup, windows)
			testutil.FailErr(t, "ApplyLiveBudget below ceiling", err)
			if outBelow.MaxWorkerSummaryChars != smallerSummary {
				t.Fatalf("below-ceiling summary = %d want %d", outBelow.MaxWorkerSummaryChars, smallerSummary)
			}

			// Persisted legacy MaxToolResultBytes above ceiling is capped at effective boundary,
			// while stored preference in provider stays untouched.
			stored := settings.SessionLimits{MaxToolResultBytes: 2_000_000}
			svc := limits.New(settings.DefaultSessionLimits(), nil)
			svc.SetProvider(stubSettingsProvider{lim: stored})
			svc.SetModelSources(nil, lookup)
			eff := svc.Effective(context.Background(), &api.Session{ID: "s1", ProviderID: "p", Model: "m"})
			if eff.MaxToolResultBytes != tc.wantToolResultCap {
				t.Fatalf("effective MaxToolResultBytes = %d want %d", eff.MaxToolResultBytes, tc.wantToolResultCap)
			}
			if stored.MaxToolResultBytes != 2_000_000 {
				t.Fatal("stored MaxToolResultBytes preference was mutated")
			}

			// Smaller explicit MaxToolResultBytes override remains effective.
			smallerTool := max(1, tc.wantToolResultCap-1000)
			svcSmall := limits.New(settings.DefaultSessionLimits(), nil)
			svcSmall.SetProvider(stubSettingsProvider{lim: settings.SessionLimits{MaxToolResultBytes: smallerTool}})
			svcSmall.SetModelSources(nil, lookup)
			effSmall := svcSmall.Effective(context.Background(), &api.Session{ID: "s1", ProviderID: "p", Model: "m"})
			if effSmall.MaxToolResultBytes != smallerTool {
				t.Fatalf("smaller explicit MaxToolResultBytes = %d want %d", effSmall.MaxToolResultBytes, smallerTool)
			}
		})
	}
}

func TestPC10Decision007UTF8MultibyteAndWorkerSummaryCodePoints(t *testing.T) {
	// 1. Worker summaries count Unicode code points (runes), not UTF-8 bytes.
	// 16384 4-byte emoji = 65536 UTF-8 bytes, still exactly 16384 code points -> legal!
	root := testutil.CheckoutRoot(t)
	loader, err := oar.NewLoader(filepath.Join(root, "schemas"))
	testutil.FailErr(t, "load oar schemas", err)
	rules, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "load effective oar policy", err)
	pipeline := oar.NewGuardPipeline(rules)

	exactRunes := strings.Repeat("🐺", 16384)
	if len(exactRunes) != 65536 || utf8.RuneCountInString(exactRunes) != 16384 {
		t.Fatalf("fixture sanity: bytes=%d runes=%d", len(exactRunes), utf8.RuneCountInString(exactRunes))
	}
	resExact, err := workercompletion.EvaluateWorkerSummary(context.Background(), workercompletion.WorkerSummaryEvalInput{
		AgentType:      "security-reviewer",
		ChildSessionID: "child-exact",
		MaxChars:       16384,
		Report:         workercompletion.WorkerCompletionReport{LegStatus: "partial", Brief: exactRunes},
		Pipeline:       pipeline,
	})
	testutil.FailErr(t, "evaluate exact 16384 code points", err)
	if resExact.HintCode == "WORKER_SUMMARY_TOO_LONG" {
		t.Fatalf("16384 Unicode code points must not trigger WORKER_SUMMARY_TOO_LONG")
	}

	overRunes := exactRunes + "🐺" // 16385 code points -> must reject!
	resOver, err := workercompletion.EvaluateWorkerSummary(context.Background(), workercompletion.WorkerSummaryEvalInput{
		AgentType:      "security-reviewer",
		ChildSessionID: "child-over",
		MaxChars:       16384,
		Report:         workercompletion.WorkerCompletionReport{LegStatus: "partial", Brief: overRunes},
		Pipeline:       pipeline,
	})
	testutil.FailErr(t, "evaluate 16385 code points", err)
	if resOver.HintCode != "WORKER_SUMMARY_TOO_LONG" {
		t.Fatalf("16385 Unicode code points got HintCode=%q want WORKER_SUMMARY_TOO_LONG", resOver.HintCode)
	}

	// 2. Drive production wiring (wiring.BuildForTestAt + real read tool + real
	//    Anthropic wire adapter) and assert on the captured wire JSON that
	//    multibyte UTF-8 tool output is bounded to <= 1024 bytes through the
	//    very last byte of the truncation notice without splitting any rune,
	//    and that full artifact recall from the spill file recovers the file.
	const capBytes = 1024
	const toolUseID = "toolu_utf8_cap_1"
	const startSentinel = "UTF8_START_狼🐺界"
	const endSentinel = "UTF8_END_狼🐺界"

	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	clk := promptcachesim.NewFakeClock(t0)
	sim := promptcachesim.NewSimulator(clk)
	counter := promptcachesim.NewFixtureCounter("pc10-utf8", func(s string) int { return max(1, len(s)/4) })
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
	coordCallNum := 0
	var captured []capturedAnthropicSend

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
		prod := modelcall.SessionProducerKind(r.Header.Get(hdrProducer))
		stepIdx, _ := strconv.Atoi(r.Header.Get(hdrStepIndex))

		mu.Lock()
		n := 0
		if prod == modelcall.ProducerCoordinator {
			coordCallNum++
			n = coordCallNum
			captured = append(captured, capturedAnthropicSend{
				LogicalID:    fmt.Sprintf("utf8-coord-%02d", n),
				AttemptIndex: 1,
				ProducerKind: prod,
				StepIndex:    n,
				Model:        parsed.Model,
				RawBody:      append([]byte(nil), raw...),
				Bins:         res.Bins,
			})
		}
		mu.Unlock()
		clk.Advance(2 * time.Second)

		var content []map[string]any
		stopReason := "end_turn"
		if prod != modelcall.ProducerCoordinator {
			content = []map[string]any{{"type": "text", "text": "ok"}}
		} else if n == 1 {
			stopReason = "tool_use"
			content = []map[string]any{{
				"type":  "tool_use",
				"id":    toolUseID,
				"name":  "read",
				"input": map[string]any{"path": "utf8.txt"},
			}}
		} else {
			content = []map[string]any{{"type": "text", "text": "UTF8_DONE"}}
		}
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          fmt.Sprintf("msg_utf8_%d", stepIdx),
			"type":        "message",
			"role":        "assistant",
			"model":       "claude-sonnet-4-6",
			"content":     content,
			"stop_reason": stopReason,
			"usage": map[string]any{
				"input_tokens":                res.Bins.Uncached,
				"output_tokens":               24,
				"cache_read_input_tokens":     res.Bins.Read,
				"cache_creation_input_tokens": res.Bins.TotalWrites(),
			},
		})
	}))
	defer srv.Close()

	hostDir := t.TempDir()
	wiring.CleanupBundledRuntime(t, filepath.Join(hostDir, "config"))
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
	h = wiring.BuildForTestAt(t, hostDir, wiring.WithLLMClient(client))
	lim := settings.DefaultSessionLimits()
	lim.MaxToolResultBytes = capBytes
	h.Sessions.Manager.Limits.SetDefaults(lim)
	h.Sessions.Manager.Limits.SetProvider(stubSettingsProvider{lim: lim})

	workspaceDir := t.TempDir()
	var sb strings.Builder
	sb.WriteString(startSentinel + "\n")
	for i := 0; i < 10; i++ {
		sb.WriteString(strings.Repeat("狼🐺界", 40) + "\n") // 400 bytes per line * 10 = 4000+ bytes
	}
	sb.WriteString(endSentinel + "\n")
	testutil.FailErr(t, "write utf8.txt", os.WriteFile(filepath.Join(workspaceDir, "utf8.txt"), []byte(sb.String()), 0o600))

	askMode := api.SessionModeAsk
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Mode: &askMode}, workspaceDir)
	testutil.FailErr(t, "create utf8 ask session", err)

	ctx, cancel := context.WithTimeout(h.OwnerCtx(t, context.Background()), 30*time.Second)
	defer cancel()
	_, err = h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "Read utf8.txt.")
	testutil.FailErr(t, "submit utf8 prompt", err)

	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(captured)
		mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	mu.Lock()
	sends := append([]capturedAnthropicSend(nil), captured...)
	mu.Unlock()
	if len(sends) < 2 {
		t.Fatalf("expected at least 2 coordinator wire sends, got %d", len(sends))
	}

	// Inspect the actual captured Anthropic wire JSON of send 2 (carrying the tool result).
	blocks := extractAnthropicToolResultBlocks(t, sends[1].RawBody, toolUseID)
	if len(blocks) == 0 {
		t.Fatalf("tool_result for %s not found in captured wire JSON", toolUseID)
	}
	totalBytes, validUTF8 := AggregateLogicalToolResultBytes(blocks)
	if !validUTF8 {
		t.Fatal("captured wire tool_result contains invalid UTF-8")
	}
	if totalBytes > capBytes {
		t.Fatalf("captured wire tool_result (including last byte of truncation notice) = %d bytes, exceeds cap %d", totalBytes, capBytes)
	}
	joined := strings.Join(blocks, "")
	if !strings.Contains(joined, "Code: TOOL_OUTPUT_TRUNCATED") {
		t.Fatalf("truncation notice missing from bounded wire tool_result: %q", joined)
	}
	spillRel := extractSpillRelPath(joined)
	if spillRel == "" {
		t.Fatalf("spill path missing from bounded wire tool_result: %q", joined)
	}
	rawSpill, err := os.ReadFile(tooloutput.DiskPath(project.HostDataDir(hostDir, sess.ProjectID), spillRel))
	testutil.FailErr(t, "read utf8 spill artifact", err)
	recovered, err := zstdcodec.Decompress(rawSpill)
	testutil.FailErr(t, "decompress utf8 spill artifact", err)
	if !strings.Contains(string(recovered), startSentinel) || !strings.Contains(string(recovered), endSentinel) {
		t.Fatalf("recalled spill missing full start/end sentinels (recovered len=%d)", len(recovered))
	}
}

func TestPC10Decision007RepeatedAdapterBlocksAndRequestAdmission(t *testing.T) {
	// Aggregate a logical tool result split across 3 repeated adapter content blocks.
	blocks := []string{
		strings.Repeat("a", 200_000),
		strings.Repeat("b", 200_000),
		strings.Repeat("c", 200_000),
	}
	totalBytes, validUTF8 := AggregateLogicalToolResultBytes(blocks)
	if !validUTF8 || totalBytes != 600_000 {
		t.Fatalf("aggregated blocks = %d valid=%v want 600000/true", totalBytes, validUTF8)
	}
	// Each individual block (200KB) is below 524,288, but the aggregated logical result (600KB) exceeds 524,288!
	sched := mustSyntheticTariff(t)
	rep := EvaluateWorkloadCost("repeated_adapter_blocks", []WorkloadStepSpec{{
		LogicalID:                             "split-blocks",
		AttemptIndex:                          1,
		StepIndex:                             1,
		ProducerKind:                          modelcall.ProducerCoordinator,
		Route:                                 "anthropic",
		ReferenceBins:                         promptcachesim.BillingBins{TotalInput: 160000, Uncached: 160000},
		PriceSchedule:                         sched,
		MaxUncachedTokens:                     160000,
		SessionUsableInput:                    196608,
		ProviderUsableInputAfterOutputReserve: 196608,
	}}, []CandidateStepObservation{{
		LogicalID:              "split-blocks",
		AttemptIndex:           1,
		StepIndex:              1,
		CallID:                 "split-blocks",
		ProducerKind:           modelcall.ProducerCoordinator,
		Route:                  "anthropic",
		Bins:                   promptcachesim.BillingBins{TotalInput: 160000, Uncached: 160000},
		SerializedInputTokens:  160000,
		LogicalToolResultBytes: []int{totalBytes},
		MaxToolResultBytes:     524288,
	}})
	if !rep.HasViolation("I16", "tool_result_limit_exceeded") {
		t.Fatalf("expected tool_result_limit_exceeded for aggregated 600KB split result, got %+v", rep.Violations)
	}

	// Verify framing + media are charged by modelcall.EstimateRequestInput against
	// min(resolvedSessionUsableInput, providerUsableInputAfterOutputReservation).
	reqWithMedia := modelcall.CompletionRequest{
		Model: "claude-sonnet-4-6",
		Messages: []api.Message{
			{
				ID:          "m1",
				Role:        api.MessageRoleTool,
				Content:     strings.Repeat("x", 4000),
				ArtifactIDs: []string{"art-1", "art-2"}, // 2 * 1600 = 3200 media tokens
			},
		},
		Tools: []api.ToolMeta{{
			Name:        "read",
			Description: "read a file",
			ArgsSchema:  map[string]any{"type": "object"},
		}},
	}
	estimated := modelcall.EstimateRequestInput(reqWithMedia)
	if estimated <= 3200+1000 {
		t.Fatalf("EstimateRequestInput must charge media + framing + content, got %d", estimated)
	}

	// Refresh request with max_tokens != 0 or exceeding prior prefix + framing must fail I16.
	refreshRep := EvaluateWorkloadCost("refresh_bounds", []WorkloadStepSpec{{
		LogicalID:                             "bad-refresh",
		AttemptIndex:                          1,
		StepIndex:                             1,
		ProducerKind:                          modelcall.ProducerRefresh,
		Route:                                 "anthropic",
		IsRefresh:                             true,
		ReferenceBins:                         promptcachesim.BillingBins{TotalInput: 50064, Read: 50000, Uncached: 64},
		PriceSchedule:                         sched,
		MaxUncachedTokens:                     64,
		AuthorizedPriorPrefix:                 50000,
		FramingAllowance:                      64,
		SessionUsableInput:                    196608,
		ProviderUsableInputAfterOutputReserve: 196608,
	}}, []CandidateStepObservation{{
		LogicalID:             "bad-refresh",
		AttemptIndex:          1,
		StepIndex:             1,
		CallID:                "bad-refresh",
		ProducerKind:          modelcall.ProducerRefresh,
		Route:                 "anthropic",
		IsRefresh:             true,
		Bins:                  promptcachesim.BillingBins{TotalInput: 50064, Read: 50000, Uncached: 64},
		SerializedInputTokens: 55000, // exceeds 50000 + 64
		RefreshMaxTokens:      128,   // must be 0
	}})
	if !refreshRep.HasViolation("I16", "refresh_bound_exceeded") {
		t.Fatalf("expected refresh_bound_exceeded violation, got %+v", refreshRep.Violations)
	}
}

// TestPC10Decision007ExplicitOver196608WithExcessiveInlineToolResult drives the
// real production host (wiring.BuildForTestAt + real read tool + real Anthropic
// wire adapter) under 1M explicit mode and asserts on the SAME captured wire send:
//
//	(a) legitimate explicit serialized input strictly over 196,608 tokens,
//	(b) legal provider/session fit within min(sessionUsable, providerUsableAfterReserve),
//	(c) decoded aggregate tool result size <= 524,288 bytes including truncation notice,
//	(d) full artifact retrieval from the on-disk spill, and
//	(e) clean qualification when feeding the actual observed wire receipts into EvaluateWorkloadCost.
func TestPC10Decision007ExplicitOver196608WithExcessiveInlineToolResult(t *testing.T) {
	const (
		explicitWindow         = 1048576
		providerUsableAfterRes = 1043456 // 1048576 - 4096 output - 1024 headroom
		derivedToolCapBytes    = 524288
		toolUseID              = "toolu_explicit_1m_huge"
		startSentinel          = "EXPLICIT_1M_FILE_START_ANCHOR"
		endSentinel            = "EXPLICIT_1M_FILE_END_ANCHOR"
	)

	t0 := time.Date(2026, 12, 13, 11, 0, 0, 0, time.UTC)
	clk := promptcachesim.NewFakeClock(t0)
	sim := promptcachesim.NewSimulator(clk)
	counter := promptcachesim.NewFixtureCounter("pc10-1m-explicit", func(s string) int { return max(1, len(s)/4) })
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
	coordCallNum := 0
	var captured []capturedAnthropicSend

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
		prod := modelcall.SessionProducerKind(r.Header.Get(hdrProducer))
		stepIdx, _ := strconv.Atoi(r.Header.Get(hdrStepIndex))

		mu.Lock()
		n := 0
		if prod == modelcall.ProducerCoordinator {
			coordCallNum++
			n = coordCallNum
			captured = append(captured, capturedAnthropicSend{
				LogicalID:    fmt.Sprintf("explicit1m-coord-%02d", n),
				AttemptIndex: 1,
				ProducerKind: prod,
				StepIndex:    n,
				Model:        parsed.Model,
				RawBody:      append([]byte(nil), raw...),
				Bins:         res.Bins,
			})
		}
		mu.Unlock()
		clk.Advance(2 * time.Second)

		var content []map[string]any
		stopReason := "end_turn"
		if prod != modelcall.ProducerCoordinator {
			content = []map[string]any{{"type": "text", "text": "ok"}}
		} else if n == 1 {
			stopReason = "tool_use"
			content = []map[string]any{{
				"type":  "tool_use",
				"id":    toolUseID,
				"name":  "read",
				"input": map[string]any{"path": "huge.txt"},
			}}
		} else {
			content = []map[string]any{{"type": "text", "text": "EXPLICIT_1M_DONE"}}
		}
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          fmt.Sprintf("msg_1m_%d", stepIdx),
			"type":        "message",
			"role":        "assistant",
			"model":       "claude-sonnet-4-6",
			"content":     content,
			"stop_reason": stopReason,
			"usage": map[string]any{
				"input_tokens":                res.Bins.Uncached,
				"output_tokens":               24,
				"cache_read_input_tokens":     res.Bins.Read,
				"cache_creation_input_tokens": res.Bins.TotalWrites(),
			},
		})
	}))
	defer srv.Close()

	hostDir := t.TempDir()
	wiring.CleanupBundledRuntime(t, filepath.Join(hostDir, "config"))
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
	h = wiring.BuildForTestAt(t, hostDir, wiring.WithLLMClient(client))

	// Configure explicit 1M window on the real host limits service.
	explicitCfg := compaction.DefaultCompactionConfig()
	explicitCfg.WindowSource = compaction.WindowSourceExplicit
	explicitCfg.ModelContextWindow = explicitWindow
	h.Sessions.Manager.Limits.SetModelSources(nil, stubContextLookup{{ProviderID: "anthropic", Model: "claude-sonnet-4-6"}: explicitWindow})
	h.Sessions.Manager.Limits.SetFallback(staticCompactionSource{cfg: explicitCfg})

	// Create workspace with an oversized file (~720 KB > 524,288 bytes) in 12 long lines
	// so `read` ingests it whole and the host caps the inline model-visible result.
	workspaceDir := t.TempDir()
	var huge strings.Builder
	huge.WriteString(startSentinel + "\n")
	lineBody := strings.Repeat("0123456789abcdef", 4500) + "\n" // 72,001 bytes per line
	for i := 0; i < 10; i++ {
		huge.WriteString(lineBody)
	}
	huge.WriteString(endSentinel + "\n")
	if huge.Len() <= derivedToolCapBytes {
		t.Fatalf("huge.txt len=%d must exceed %d", huge.Len(), derivedToolCapBytes)
	}
	testutil.FailErr(t, "write huge.txt", os.WriteFile(filepath.Join(workspaceDir, "huge.txt"), []byte(huge.String()), 0o600))

	askMode := api.SessionModeAsk
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Mode: &askMode}, workspaceDir)
	testutil.FailErr(t, "create explicit 1m session", err)

	ctx, cancel := context.WithTimeout(h.OwnerCtx(t, context.Background()), 45*time.Second)
	defer cancel()

	// Seed legitimate prior conversation history (~220,000 tokens > 196,608) in SQLite.
	priorChunk := strings.Repeat("alpha beta gamma delta ", 4000) // ~92,000 bytes (~23,000 tokens)
	priorMsgs := make([]api.Message, 0, 10)
	for i := 0; i < 10; i++ {
		role := api.MessageRoleUser
		if i%2 == 1 {
			role = api.MessageRoleAssistant
		}
		priorMsgs = append(priorMsgs, api.Message{
			ID:      fmt.Sprintf("prior-%02d", i+1),
			Role:    role,
			Content: priorChunk,
		})
	}
	testutil.FailErr(t, "seed prior >196608 history", h.Store.Transcript.AppendMessages(ctx, sess.ID, priorMsgs...))

	// Verify effective session limits on the real host derive 524,288 bytes under 1M explicit.
	effLim := h.Sessions.Manager.Limits.Effective(ctx, sess)
	if effLim.MaxToolResultBytes != derivedToolCapBytes {
		t.Fatalf("real host effective MaxToolResultBytes = %d want %d", effLim.MaxToolResultBytes, derivedToolCapBytes)
	}

	// Build the independent reference stream BEFORE candidate execution from shipped
	// config budgets and the scripted fixture (never from candidate observations).
	cfgSnap, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "load shipped config budget snapshot", err)
	sched := mustSyntheticTariff(t)
	const (
		expectedRoute      = "anthropic"
		expectedModel      = "claude-sonnet-4-6"
		priorHistoryTokens = 230000 // 10 seeded messages x 92,000 bytes / 4
		minReadFloor       = 200000 // seeded prior history must remain cache-resident on send 2
	)
	standingCap := cfgSnap.CoordinatorTripartiteLimitBytes/4 + cfgSnap.CoordinatorToolsLimitBytes/4 + cfgSnap.CoordinatorInjectsLimitBytes/4 + 16384
	history1Cap := priorHistoryTokens + 8192
	tail1Cap := 8192
	write5m2Cap := derivedToolCapBytes/4 + 16384 // <= 524,288-byte tool result + framing (strictly < cold history rewrite)
	uncached2Cap := derivedToolCapBytes/4 + 16384
	refRead2 := standingCap + history1Cap

	preDeclaredRef := []WorkloadStepSpec{
		{
			LogicalID:                             "explicit1m-coord-01",
			AttemptIndex:                          1,
			StepIndex:                             1,
			Checkpoint:                            "explicit_1m_cold_launch",
			ProducerKind:                          modelcall.ProducerCoordinator,
			Route:                                 expectedRoute,
			Model:                                 expectedModel,
			IsColdBoundary:                        true,
			ReferenceBins:                         promptcachesim.BillingBins{TotalInput: standingCap + history1Cap + tail1Cap, WriteByTTL: map[time.Duration]int{time.Hour: standingCap, 5 * time.Minute: history1Cap}, Uncached: tail1Cap},
			PriceSchedule:                         sched,
			MaxUncachedTokens:                     tail1Cap,
			MaxWriteByTTL:                         map[time.Duration]int{time.Hour: standingCap, 5 * time.Minute: history1Cap},
			SessionUsableInput:                    explicitWindow,
			ProviderUsableInputAfterOutputReserve: providerUsableAfterRes,
		},
		{
			LogicalID:                             "explicit1m-coord-02",
			AttemptIndex:                          1,
			StepIndex:                             2,
			Checkpoint:                            "explicit_1m_warm_tool_resume",
			ProducerKind:                          modelcall.ProducerCoordinator,
			Route:                                 expectedRoute,
			Model:                                 expectedModel,
			IsColdBoundary:                        false,
			ReferenceBins:                         promptcachesim.BillingBins{TotalInput: refRead2 + write5m2Cap + 4096, Read: refRead2, WriteByTTL: map[time.Duration]int{5 * time.Minute: write5m2Cap}, Uncached: 4096},
			PriceSchedule:                         sched,
			MaxUncachedTokens:                     uncached2Cap,
			MaxWriteByTTL:                         map[time.Duration]int{5 * time.Minute: write5m2Cap},
			MinReadFloor:                          minReadFloor,
			EligibleStandingDemand:                10000,
			EligibleHistoryDemand:                 minReadFloor,
			RequiredTierHits:                      []string{"standing", "history"},
			SessionUsableInput:                    explicitWindow,
			ProviderUsableInputAfterOutputReserve: providerUsableAfterRes,
		},
	}

	_, err = h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "Read huge.txt and report its anchors.")
	testutil.FailErr(t, "submit explicit 1m prompt", err)

	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(captured)
		mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	mu.Lock()
	sends := append([]capturedAnthropicSend(nil), captured...)
	mu.Unlock()
	if len(sends) < 2 {
		t.Fatalf("expected at least 2 coordinator wire sends, got %d", len(sends))
	}

	// On the SAME captured wire send (send 2, carrying both the >196,608-token history
	// and the truncated huge.txt tool_result):
	send2 := sends[1]

	// (a) Legitimate explicit serialized input strictly over 196,608 tokens.
	if send2.Bins.TotalInput <= 196608 {
		t.Fatalf("captured send 2 TotalInput = %d tokens, must strictly exceed maxLive 196608", send2.Bins.TotalInput)
	}
	// (b) Legal provider/session fit within min(sessionUsable, providerUsableAfterReserve).
	if send2.Bins.TotalInput > providerUsableAfterRes {
		t.Fatalf("captured send 2 TotalInput = %d exceeded provider usable input %d", send2.Bins.TotalInput, providerUsableAfterRes)
	}
	// (c) Decoded aggregate tool result size <= 524,288 bytes including truncation notice.
	blocks := extractAnthropicToolResultBlocks(t, send2.RawBody, toolUseID)
	if len(blocks) == 0 {
		t.Fatalf("tool_result %s missing from captured send 2 wire JSON", toolUseID)
	}
	aggBytes, validUTF8 := AggregateLogicalToolResultBytes(blocks)
	if !validUTF8 {
		t.Fatal("captured send 2 tool_result contains invalid UTF-8")
	}
	if aggBytes > derivedToolCapBytes {
		t.Fatalf("captured send 2 tool_result = %d bytes, exceeds derived cap %d", aggBytes, derivedToolCapBytes)
	}
	joined := strings.Join(blocks, "")
	if !strings.Contains(joined, "Code: TOOL_OUTPUT_TRUNCATED") {
		t.Fatalf("captured send 2 tool_result missing TOOL_OUTPUT_TRUNCATED notice")
	}
	// (d) Full artifact retrieval from on-disk spill preserves both start and end sentinels.
	spillRel := extractSpillRelPath(joined)
	if spillRel == "" {
		t.Fatalf("captured send 2 tool_result missing spill path")
	}
	rawSpill, err := os.ReadFile(tooloutput.DiskPath(project.HostDataDir(hostDir, sess.ProjectID), spillRel))
	testutil.FailErr(t, "read huge.txt spill artifact", err)
	recovered, err := zstdcodec.Decompress(rawSpill)
	testutil.FailErr(t, "decompress huge.txt spill artifact", err)
	if !strings.Contains(string(recovered), startSentinel) || !strings.Contains(string(recovered), endSentinel) {
		t.Fatalf("recalled huge.txt spill missing start/end sentinels (len=%d)", len(recovered))
	}
	if len(recovered) <= derivedToolCapBytes {
		t.Fatalf("recalled huge.txt spill len=%d must exceed inline cap %d", len(recovered), derivedToolCapBytes)
	}

	// (e) Qualify the actual observed wire receipts against the pre-declared reference.
	candObs := make([]CandidateStepObservation, 0, len(sends))
	for i, s := range sends {
		var toolSizes []int
		var tierHits map[string]bool
		if i == 1 {
			toolSizes = []int{aggBytes}
			tierHits = map[string]bool{
				"standing": s.Bins.Read > 0,
				"history":  s.Bins.Read >= minReadFloor,
			}
		}
		candObs = append(candObs, CandidateStepObservation{
			LogicalID:              s.LogicalID,
			AttemptIndex:           s.AttemptIndex,
			StepIndex:              s.StepIndex,
			CallID:                 s.LogicalID,
			ProducerKind:           s.ProducerKind,
			Route:                  expectedRoute,
			Model:                  s.Model,
			Bins:                   s.Bins,
			TierHits:               tierHits,
			SerializedInputTokens:  s.Bins.TotalInput,
			LogicalToolResultBytes: toolSizes,
			MaxToolResultBytes:     derivedToolCapBytes,
		})
	}
	oracleRep := EvaluateWorkloadCost("explicit_1m_live_wire", preDeclaredRef, candObs)
	if len(oracleRep.Violations) != 0 {
		t.Fatalf("observed wire receipts failed pre-declared reference: %+v", oracleRep.Violations)
	}

	// (f) Negative control 1: inject an extra distinct logical call into the same
	//     observed stream and prove it fails against the unchanged pre-declared reference.
	withExtraCall := append(append([]CandidateStepObservation(nil), candObs...), CandidateStepObservation{
		LogicalID:             "explicit1m-extra-aux",
		AttemptIndex:          1,
		StepIndex:             3,
		CallID:                "explicit1m-extra-aux",
		ProducerKind:          modelcall.ProducerSessionTitle,
		Route:                 expectedRoute,
		Model:                 expectedModel,
		Bins:                  promptcachesim.BillingBins{TotalInput: 1000, Uncached: 1000},
		SerializedInputTokens: 1000,
	})
	extraRep := EvaluateWorkloadCost("explicit_1m_extra_call_neg", preDeclaredRef, withExtraCall)
	if !extraRep.HasViolation("I18", "extra_auxiliary_call") {
		t.Fatalf("injected extra logical call must fail I18/extra_auxiliary_call against unchanged reference, got %+v", extraRep.Violations)
	}

	// (g) Negative control 2: inject a cold rewrite on send 2 into the same observed
	//     stream and prove it fails write-TTL, read-floor, tier-hit, and cost checks
	//     against the unchanged pre-declared reference.
	withColdRewrite := append([]CandidateStepObservation(nil), candObs...)
	coldBins := promptcachesim.BillingBins{
		TotalInput: send2.Bins.TotalInput,
		Read:       0,
		WriteByTTL: map[time.Duration]int{5 * time.Minute: send2.Bins.Read + send2.Bins.WriteByTTL[5*time.Minute]},
		Uncached:   send2.Bins.Uncached,
	}
	withColdRewrite[1].Bins = coldBins
	withColdRewrite[1].TierHits = map[string]bool{"standing": false, "history": false}
	coldRep := EvaluateWorkloadCost("explicit_1m_cold_rewrite_neg", preDeclaredRef, withColdRewrite)
	for _, want := range []struct {
		inv, cause string
	}{
		{"I10", "write_ttl_exceeded"},
		{"I12", "read_floor_missed"},
		{"I12", "missing_tier_hit"},
		{"I10", "step_cost_exceeded"},
	} {
		if !coldRep.HasViolation(want.inv, want.cause) {
			t.Errorf("injected cold rewrite must fail [%s/%s] against unchanged reference, got %+v", want.inv, want.cause, coldRep.Violations)
		}
	}
}
