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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/limits"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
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

// pc10AnthropicLoopbackClient registers ONE stable per-cell direct-Anthropic
// provider on the host llm.Registry once per boot with the cell's declared
// physical context window and a stable fixture credential, passing correlation
// outside auth via a loopback-only RoundTripper, establishing controls before
// production screening, and letting Registry.Get perform outbound screening.
type pc10AnthropicLoopbackClient struct {
	loopbackURL  string
	policy       providerprofile.PromptCachePolicy
	providerID   string
	modelID      string
	apiKey       string
	windowTokens int
	bootID       string
	registryFn   func() *llm.Registry
	seq          atomic.Int64

	initOnce  sync.Once
	initErr   error
	decorated modelcall.Provider
	rawProv   *anthropic.Provider
}

func (c *pc10AnthropicLoopbackClient) CloseIdleConnections() {
	if c != nil && c.rawProv != nil {
		c.rawProv.CloseIdleConnections()
	}
}

// Register eagerly registers the stable direct-Anthropic provider on the host
// llm.Registry before session creation or pricing resolution.
func (c *pc10AnthropicLoopbackClient) Register() error {
	_, _, _, err := c.resolveRoute()
	return err
}

func (c *pc10AnthropicLoopbackClient) resolveRoute() (modelcall.Provider, string, string, error) {
	c.initOnce.Do(func() {
		reg := c.registryFn()
		if reg == nil {
			c.initErr = fmt.Errorf("fail-closed: llm.Registry unavailable")
			return
		}
		provID := strings.TrimSpace(c.providerID)
		if provID == "" {
			provID = "pc10-claude-route"
		}
		modelID := strings.TrimSpace(c.modelID)
		if modelID == "" {
			modelID = "claude-sonnet-4-6"
		}
		win := c.windowTokens
		if win <= 0 {
			win = 131072
		}
		apiKey := strings.TrimSpace(c.apiKey)
		if apiKey == "" {
			apiKey = "fixture-key"
		}
		ap := anthropic.New(provID, c.loopbackURL, apiKey, []modelinfo.Entry{{ID: modelID, ContextLength: win}}).
			WithPromptCache(c.policy).
			WithHTTPClient(&http.Client{Transport: &correlationRoundTripper{base: http.DefaultTransport}})
		if err := reg.Register(ap); err != nil {
			ap.CloseIdleConnections()
			c.initErr = fmt.Errorf("register stable anthropic provider %s: %w", provID, err)
			return
		}
		dec, err := reg.Get(provID)
		if err != nil {
			ap.CloseIdleConnections()
			c.initErr = fmt.Errorf("resolve stable anthropic provider %s via Registry.Get: %w", provID, err)
			return
		}
		c.providerID = provID
		c.modelID = modelID
		c.rawProv = ap
		c.decorated = dec
	})
	return c.decorated, c.providerID, c.modelID, c.initErr
}

func (c *pc10AnthropicLoopbackClient) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	decorated, routeID, modelID, err := c.resolveRoute()
	if err != nil {
		return nil, err
	}
	prodKind, err := resolveProductionProducerKind(ctx, req)
	if err != nil {
		return nil, err
	}
	callID := strings.TrimSpace(req.Debug.CallID)
	if callID == "" {
		return nil, fmt.Errorf("missing production dispatch CallID (producer=%s)", prodKind)
	}
	// Establish all controls (model, thinking) BEFORE production screening via Registry.Get.
	if trimmed := strings.TrimSpace(req.Model); trimmed == "" || trimmed == "mock" {
		req.Model = modelID
	}
	if req.ThinkingOverride == nil {
		thinkOff := false
		req.ThinkingOverride = &modelcall.ThinkingOverride{Enabled: &thinkOff}
	}
	step := int(c.seq.Add(1))
	bootPrefix := strings.TrimSpace(c.bootID)
	if bootPrefix == "" {
		bootPrefix = "boot1"
	}
	lid := bootPrefix + ":" + callID
	ctx = withWireCorrelation(ctx, wireCorrelation{
		logicalID: lid,
		producer:  prodKind,
		step:      step,
		routeID:   routeID,
	})
	return decorated.Complete(ctx, req)
}

func (c *pc10AnthropicLoopbackClient) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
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

type capturedAnthropicSend struct {
	CallID       string
	RawCallID    string
	AttemptIndex int
	IsRetry      bool
	ProducerKind modelcall.SessionProducerKind
	StepIndex    int
	RouteID      string
	EndpointPath string
	Model        string
	RawBody      []byte
	Parsed       *promptcachesim.ParsedRequest
	SimResult    *promptcachesim.SimResult
}

// standingSectionEnd returns the exact token offset at the end of the standing
// sections (tools + system) independently of where the candidate placed markers.
func standingSectionEnd(parsed *promptcachesim.ParsedRequest) int {
	offset := 0
	standingEnd := 0
	for _, pos := range parsed.Positions {
		offset += pos.Tokens
		if pos.Section == promptcachesim.LocationTools || pos.Section == promptcachesim.LocationSystem {
			standingEnd = offset
		}
	}
	return standingEnd
}

// proveTierHitsFromIntervals verifies standing and history tier hits strictly
// from contiguous "read" intervals in simRes.Intervals against the independent
// standing and prior-history token boundaries (never from aggregate Read sums).
func proveTierHitsFromIntervals(intervals []promptcachesim.IntervalRecord, standingBoundary, historyBoundary int) map[string]bool {
	readCoveredThrough := 0
	for _, iv := range intervals {
		if iv.Bin != "read" {
			continue
		}
		if iv.StartTokens <= readCoveredThrough && iv.EndTokens > readCoveredThrough {
			readCoveredThrough = iv.EndTokens
		}
	}
	return map[string]bool{
		"standing": standingBoundary > 0 && readCoveredThrough >= standingBoundary,
		"history":  historyBoundary > standingBoundary && readCoveredThrough >= historyBoundary,
	}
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

// extractAnthropicCommandToolPair locates an assistant tool_use block for
// "command" in an Anthropic Messages wire body, reads its actual host-generated
// id, and returns the paired tool_result content blocks matching tool_use_id.
func extractAnthropicCommandToolPair(t *testing.T, rawBody []byte) (toolUseID, cmdText string, resultBlocks []string, ok bool) {
	t.Helper()
	var req struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	testutil.FailErr(t, "unmarshal anthropic wire body", json.Unmarshal(rawBody, &req))
	var matchedID, matchedCmd string
	for _, msg := range req.Messages {
		if msg.Role != "assistant" {
			continue
		}
		var parts []struct {
			Type  string         `json:"type"`
			ID    string         `json:"id"`
			Name  string         `json:"name"`
			Input map[string]any `json:"input"`
		}
		if err := json.Unmarshal(msg.Content, &parts); err != nil {
			continue
		}
		for _, part := range parts {
			if part.Type == "tool_use" && part.Name == "command" && part.ID != "" {
				matchedID = part.ID
				matchedCmd, _ = part.Input["command"].(string)
			}
		}
	}
	if matchedID == "" {
		return "", "", nil, false
	}
	blocks := extractAnthropicToolResultBlocks(t, rawBody, matchedID)
	if len(blocks) == 0 {
		return matchedID, matchedCmd, nil, false
	}
	return matchedID, matchedCmd, blocks, true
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
	testutil.FailErr(t, "install bundled anchor catalog", anchorcatalog.InstallBundled())
	profile := filepath.Join(root, "lycaon", "config", "packs", "painted-wolf", "platform", "host", "anchors", "oar-profile.yaml")
	declaration, err := oar.LoadEngineDeclaration(profile)
	testutil.FailErr(t, "load oar engine declaration", err)
	oar.InstallEngineDeclaration(declaration)
	loader, err := oar.NewLoader(filepath.Join(root, "schemas"))
	testutil.FailErr(t, "load oar schemas", err)
	rules, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "load effective oar policy", err)
	pipeline := oar.NewGuardPipeline(rules, loader, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorWorkerReportCheck)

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

	// 2. Drive production wiring (wiring.BuildForTestAt + real command tool + real
	//    Anthropic wire adapter), retain EVERY physical send, wait for full
	//    workload completion, and assert on the captured wire JSON that
	//    multibyte UTF-8 tool output is bounded to <= 1536 bytes through the
	//    very last byte of the truncation notice without splitting any rune,
	//    and that full artifact recall from the spill file recovers the file.
	const capBytes = 1536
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
	attemptCounts := make(map[string]int)
	var captured []capturedAnthropicSend

	const utf8RouteID = "pc10-utf8-claude-route"
	const utf8ModelID = "claude-sonnet-4-6"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		callID, prod, stepIdx, routeID := extractRequestCorrelation(r)
		parsed, pErr := promptcachesim.ParseAnthropicRequest(raw, claudeProf, counter, promptcachesim.ParseOptions{HasVolatileTail: true})
		if pErr != nil {
			http.Error(w, pErr.Error(), http.StatusBadRequest)
			return
		}
		res, sErr := simulateAnthropicWireStrict(sim, raw, claudeProf, counter, promptcachesim.ParseOptions{HasVolatileTail: true}, routeID, utf8RouteID, utf8ModelID)
		if sErr != nil {
			http.Error(w, sErr.Error(), http.StatusBadRequest)
			return
		}

		mu.Lock()
		attemptCounts[callID]++
		attIdx := attemptCounts[callID]
		n := 0
		if prod == modelcall.ProducerCoordinator {
			coordCallNum++
			n = coordCallNum
		}
		_, rawCallID, _ := strings.Cut(callID, ":")
		// Retain EVERY physical send (never drop non-coordinator or retry traffic).
		captured = append(captured, capturedAnthropicSend{
			CallID:       callID,
			RawCallID:    rawCallID,
			AttemptIndex: attIdx,
			IsRetry:      attIdx > 1,
			ProducerKind: prod,
			StepIndex:    stepIdx,
			RouteID:      routeID,
			EndpointPath: r.URL.Path,
			Model:        parsed.Model,
			RawBody:      append([]byte(nil), raw...),
			Parsed:       parsed,
			SimResult:    res,
		})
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
				"name":  "command",
				"input": map[string]any{"command": "cat utf8.txt"},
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
	client := &pc10AnthropicLoopbackClient{
		loopbackURL:  srv.URL,
		policy:       claudePolicy,
		providerID:   utf8RouteID,
		modelID:      utf8ModelID,
		windowTokens: 131072,
		bootID:       "pc10-utf8-boot1",
		registryFn: func() *llm.Registry {
			if h == nil || h.Sessions == nil || h.Sessions.Manager == nil {
				return nil
			}
			return h.Sessions.Manager.Coordinator.Model.LLMService.Registry
		},
	}
	t.Cleanup(client.CloseIdleConnections)
	h = wiring.BuildForTestAt(t, hostDir, wiring.WithLLMClient(client))
	testutil.FailErr(t, "eagerly register utf8 anthropic provider", client.Register())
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
	expectedContent := sb.String()
	testutil.FailErr(t, "write utf8.txt", os.WriteFile(filepath.Join(workspaceDir, "utf8.txt"), []byte(expectedContent), 0o600))

	askMode := api.SessionModeAsk
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Mode: &askMode, ProviderID: utf8RouteID, Model: utf8ModelID}, workspaceDir)
	testutil.FailErr(t, "create utf8 ask session", err)

	ctx, cancel := context.WithTimeout(h.OwnerCtx(t, context.Background()), 30*time.Second)
	defer cancel()
	_, err = h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "Read utf8.txt.")
	testutil.FailErr(t, "submit utf8 prompt", err)

	// Wait for full workload completion (final assistant reply persisted) before sealing receipts.
	settled := false
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		msgs, lErr := h.Store.Transcript.GetMessages(ctx, sess.ID)
		testutil.FailErr(t, "get utf8 transcript", lErr)
		for _, m := range msgs {
			if m.Role == api.MessageRoleAssistant && strings.Contains(m.Content, "UTF8_DONE") {
				settled = true
				break
			}
		}
		if settled {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !settled {
		t.Fatal("utf8 workload did not settle with final assistant message")
	}

	mu.Lock()
	sends := append([]capturedAnthropicSend(nil), captured...)
	mu.Unlock()
	if len(sends) < 2 {
		t.Fatalf("expected at least 2 physical wire sends, got %d", len(sends))
	}
	for i, s := range sends {
		if s.SimResult == nil || s.SimResult.Rejected || len(s.SimResult.Violations) != 0 {
			t.Fatalf("captured send[%d] (%s) rejected or has wire violations: rejected=%v violations=%+v", i, s.CallID, s.SimResult.Rejected, s.SimResult.Violations)
		}
		if s.RouteID != utf8RouteID || s.EndpointPath != "/messages" || s.Model != utf8ModelID {
			t.Fatalf("captured send[%d] unexpected route/endpoint/model: route=%q path=%q model=%q", i, s.RouteID, s.EndpointPath, s.Model)
		}
	}

	// Inspect the actual captured Anthropic wire JSON of send 2 using the host-generated tool ID.
	matchedID, matchedCmd, blocks, ok := extractAnthropicCommandToolPair(t, sends[1].RawBody)
	if !ok || len(blocks) == 0 || !strings.Contains(matchedCmd, "utf8.txt") {
		t.Fatalf("paired command tool_use/tool_result not found in captured wire JSON (id=%q cmd=%q ok=%v)", matchedID, matchedCmd, ok)
	}
	totalBytes, validUTF8 := AggregateLogicalToolResultBytes(blocks)
	if !validUTF8 {
		t.Fatal("captured wire tool_result contains invalid UTF-8")
	}
	if totalBytes > capBytes {
		t.Fatalf("captured wire tool_result (including data header and last byte of truncation notice) = %d bytes, exceeds cap %d", totalBytes, capBytes)
	}
	joined := strings.Join(blocks, "")
	// Also verify the persisted SQLite tool message obeys capBytes directly.
	persistedMsgs, err := h.Store.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "get persisted utf8 transcript", err)
	sawPersistedTool := false
	for _, m := range persistedMsgs {
		if m.Role == api.MessageRoleTool && m.ToolResult != nil {
			sawPersistedTool = true
			if !utf8.ValidString(m.ToolResult.Content) {
				t.Fatal("persisted tool_result contains invalid UTF-8")
			}
			if len(m.ToolResult.Content) > capBytes {
				t.Fatalf("persisted tool_result = %d bytes, exceeds cap %d", len(m.ToolResult.Content), capBytes)
			}
		}
	}
	if !sawPersistedTool {
		t.Fatal("expected persisted tool message in utf8 transcript")
	}
	if !strings.Contains(joined, startSentinel) {
		t.Fatalf("captured wire tool_result missing start sentinel (command output not present): %q", joined)
	}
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
	var recoveredCmd struct {
		Stdout string `json:"stdout"`
	}
	testutil.FailErr(t, "unmarshal recovered 1536-byte command spill JSON", json.Unmarshal(recovered, &recoveredCmd))
	if recoveredCmd.Stdout != expectedContent {
		t.Fatalf("1536-byte recalled spill stdout mismatch: got %d bytes, want exact %d bytes of utf8.txt", len(recoveredCmd.Stdout), len(expectedContent))
	}
	if !strings.Contains(recoveredCmd.Stdout, startSentinel) || !strings.Contains(recoveredCmd.Stdout, endSentinel) {
		t.Fatalf("recalled spill missing full start/end sentinels (recovered len=%d)", len(recovered))
	}

	// 3. Also retain the tighter 1024-byte override scenario on the same real host:
	//    demonstrate bounded truthful delivery (<= 1024 bytes, valid UTF-8) AND
	//    prove no lost spill locator on refusal so the full artifact is recovered.
	t.Run("tight_1024_byte_override_preserves_locator_and_recovery", func(t *testing.T) {
		const tightCap = 1024
		limTight := settings.DefaultSessionLimits()
		limTight.MaxToolResultBytes = tightCap
		h.Sessions.Manager.Limits.SetDefaults(limTight)
		h.Sessions.Manager.Limits.SetProvider(stubSettingsProvider{lim: limTight})

		mu.Lock()
		coordCallNum = 0
		captured = nil
		mu.Unlock()

		sessTight, err := h.Store.Sessions.Create(ctx, api.CreateSessionRequest{
			Mode:            &askMode,
			ProviderID:      utf8RouteID,
			Model:           utf8ModelID,
			ProjectID:       sess.ProjectID,
			WorkspaceRootID: sess.WorkspaceRootID,
		}, sess.ProjectID)
		testutil.FailErr(t, "create tight 1024 ask session", err)

		_, err = h.Sessions.Manager.Submissions.Prompt(ctx, sessTight.ID, "Read utf8.txt under 1024-byte cap.")
		testutil.FailErr(t, "submit tight 1024 prompt", err)

		settledTight := false
		dlTight := time.Now().Add(20 * time.Second)
		for time.Now().Before(dlTight) {
			msgs, lErr := h.Store.Transcript.GetMessages(ctx, sessTight.ID)
			testutil.FailErr(t, "get tight 1024 transcript", lErr)
			for _, m := range msgs {
				if m.Role == api.MessageRoleAssistant && strings.Contains(m.Content, "UTF8_DONE") {
					settledTight = true
					break
				}
			}
			if settledTight {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if !settledTight {
			t.Fatal("tight 1024 workload did not settle")
		}
		mu.Lock()
		tightSends := append([]capturedAnthropicSend(nil), captured...)
		mu.Unlock()
		if len(tightSends) < 2 {
			t.Fatalf("expected at least 2 sends under 1024-byte cap, got %d", len(tightSends))
		}
		_, matchedCmdTight, tightBlocks, okTight := extractAnthropicCommandToolPair(t, tightSends[1].RawBody)
		if !okTight || len(tightBlocks) == 0 || !strings.Contains(matchedCmdTight, "utf8.txt") {
			t.Fatalf("paired command tool_use/tool_result missing under 1024-byte cap")
		}
		tightTotal, tightValidUTF8 := AggregateLogicalToolResultBytes(tightBlocks)
		if !tightValidUTF8 {
			t.Fatal("1024-byte wire tool_result contains invalid UTF-8")
		}
		if tightTotal > tightCap {
			t.Fatalf("1024-byte wire tool_result = %d bytes, exceeds cap %d", tightTotal, tightCap)
		}
		tightJoined := strings.Join(tightBlocks, "")
		if !strings.Contains(tightJoined, "Code: TOOL_OUTPUT_TRUNCATED") {
			t.Fatalf("1024-byte wire tool_result missing TOOL_OUTPUT_TRUNCATED notice: %q", tightJoined)
		}
		if strings.Contains(tightJoined, "TOOL_RESULT_TOO_LARGE") {
			t.Fatalf("1024-byte wire tool_result unexpectedly refused instead of bounded delivery: %q", tightJoined)
		}
		tightSpillRel := extractSpillRelPath(tightJoined)
		if tightSpillRel == "" {
			t.Fatalf("1024-byte wire tool_result lost spill locator on truncation: %q", tightJoined)
		}
		tightRawSpill, rErr := os.ReadFile(tooloutput.DiskPath(project.HostDataDir(hostDir, sessTight.ProjectID), tightSpillRel))
		testutil.FailErr(t, "read 1024-byte spill artifact", rErr)
		tightRecovered, dErr := zstdcodec.Decompress(tightRawSpill)
		testutil.FailErr(t, "decompress 1024-byte spill artifact", dErr)
		var tightRecoveredCmd struct {
			Stdout string `json:"stdout"`
		}
		testutil.FailErr(t, "unmarshal recovered 1024-byte command spill JSON", json.Unmarshal(tightRecovered, &tightRecoveredCmd))
		if tightRecoveredCmd.Stdout != expectedContent {
			t.Fatalf("1024-byte recalled spill stdout mismatch: got %d bytes, want exact %d bytes of utf8.txt", len(tightRecoveredCmd.Stdout), len(expectedContent))
		}
		if !strings.Contains(tightRecoveredCmd.Stdout, startSentinel) || !strings.Contains(tightRecoveredCmd.Stdout, endSentinel) {
			t.Fatalf("1024-byte recalled spill missing full start/end sentinels (len=%d)", len(tightRecovered))
		}
	})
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
	if !rep.HasViolation("I17", "tool_result_limit_exceeded") {
		t.Fatalf("expected I17/tool_result_limit_exceeded for aggregated 600KB split result, got %+v", rep.Violations)
	}
	if rep.HasViolation("I16", "tool_result_limit_exceeded") {
		t.Fatalf("individual tool result overflow must be classified under I17, not I16: %+v", rep.Violations)
	}

	// Verify I17/tool_result_limit_exceeded uses each window mode's independently
	// derived MaxToolResultBytes ceiling (both auto and explicit) while total
	// request input stays legal under I16.
	windows := modelinfo.DefaultModelContextWindows()
	policy := llm.ModelPolicy{Coordinator: llm.ModelRef{ProviderID: "p", Model: "m"}}
	for _, wm := range []struct {
		name    string
		window  int
		source  string
		wantCap int
	}{
		{"32k_auto", 32768, compaction.WindowSourceAuto, 65536},
		{"32k_explicit", 32768, compaction.WindowSourceExplicit, 65536},
		{"131k_auto", 131072, compaction.WindowSourceAuto, 262144},
		{"1m_auto", 1048576, compaction.WindowSourceAuto, 524288},
		{"1m_explicit", 1048576, compaction.WindowSourceExplicit, 524288},
	} {
		cfg := compaction.DefaultCompactionConfig()
		cfg.WindowSource = wm.source
		if wm.source == compaction.WindowSourceExplicit {
			cfg.ModelContextWindow = wm.window
		}
		lookup := stubContextLookup{{ProviderID: "p", Model: "m"}: wm.window}
		outCfg, derived, err := llm.ApplyLiveBudget(cfg, policy, lookup, windows)
		testutil.FailErr(t, "ApplyLiveBudget "+wm.name, err)
		if derived.MaxToolResultBytes != wm.wantCap {
			t.Fatalf("%s derived MaxToolResultBytes = %d want %d", wm.name, derived.MaxToolResultBytes, wm.wantCap)
		}
		usable := outCfg.ModelContextWindow
		reqToks := usable / 2
		modeRep := EvaluateWorkloadCost("i17_"+wm.name, []WorkloadStepSpec{{
			LogicalID:                             "tool-cap-" + wm.name,
			AttemptIndex:                          1,
			StepIndex:                             1,
			ProducerKind:                          modelcall.ProducerCoordinator,
			Route:                                 "anthropic",
			ReferenceBins:                         promptcachesim.BillingBins{TotalInput: reqToks, Uncached: reqToks},
			PriceSchedule:                         sched,
			MaxUncachedTokens:                     reqToks,
			SessionUsableInput:                    usable,
			ProviderUsableInputAfterOutputReserve: usable,
		}}, []CandidateStepObservation{{
			LogicalID:              "tool-cap-" + wm.name,
			AttemptIndex:           1,
			StepIndex:              1,
			CallID:                 "tool-cap-" + wm.name,
			ProducerKind:           modelcall.ProducerCoordinator,
			Route:                  "anthropic",
			Bins:                   promptcachesim.BillingBins{TotalInput: reqToks, Uncached: reqToks},
			SerializedInputTokens:  reqToks,
			LogicalToolResultBytes: []int{derived.MaxToolResultBytes + 1},
			MaxToolResultBytes:     derived.MaxToolResultBytes,
		}})
		if !modeRep.HasViolation("I17", "tool_result_limit_exceeded") {
			t.Fatalf("%s expected I17/tool_result_limit_exceeded for cap+1 (%d), got %+v", wm.name, derived.MaxToolResultBytes+1, modeRep.Violations)
		}
		if modeRep.HasViolation("I16", "") {
			t.Fatalf("%s legal total request input must not trigger I16, got %+v", wm.name, modeRep.Violations)
		}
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
		Tools: []tools.ToolMeta{{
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
// wire adapter) under 1M explicit mode, retains EVERY physical send with its
// real dispatch CallID/StepIndex/AttemptIndex, waits for full workload
// completion before sealing receipts, asserts simulator non-rejection and
// interval-based standing/history tier hits, and verifies on the SAME captured
// wire send:
//
//	(a) legitimate explicit serialized input strictly over 196,608 tokens,
//	(b) legal provider/session fit within min(sessionUsable, providerUsableAfterReserve),
//	(c) decoded aggregate tool result size <= 524,288 bytes including truncation notice,
//	(d) full artifact retrieval from the on-disk spill,
//	(e) clean qualification against the pre-declared independent reference, and
//	(f) injecting an extra helper send, a physical retry, and a cold rewrite
//	    through the real capture boundary each fail against the unchanged reference.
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
	attemptCounts := make(map[string]int)
	var captured []capturedAnthropicSend

	const (
		explicitRouteID = "pc10-explicit-1m-claude-route"
		explicitModelID = "claude-sonnet-4-6"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		callID, prod, stepIdx, routeID := extractRequestCorrelation(r)
		parsed, pErr := promptcachesim.ParseAnthropicRequest(raw, claudeProf, counter, promptcachesim.ParseOptions{HasVolatileTail: true})
		if pErr != nil {
			http.Error(w, pErr.Error(), http.StatusBadRequest)
			return
		}
		res, sErr := simulateAnthropicWireStrict(sim, raw, claudeProf, counter, promptcachesim.ParseOptions{HasVolatileTail: true}, routeID, explicitRouteID, explicitModelID)
		if sErr != nil {
			http.Error(w, sErr.Error(), http.StatusBadRequest)
			return
		}

		mu.Lock()
		attemptCounts[callID]++
		attIdx := attemptCounts[callID]
		n := 0
		if prod == modelcall.ProducerCoordinator && attIdx == 1 {
			coordCallNum++
			n = coordCallNum
		}
		_, rawCallID, _ := strings.Cut(callID, ":")
		// Retain EVERY physical send (coordinator, helper, and retries) with real
		// dispatch identity, route identity, endpoint path, and physical attempt index.
		captured = append(captured, capturedAnthropicSend{
			CallID:       callID,
			RawCallID:    rawCallID,
			AttemptIndex: attIdx,
			IsRetry:      attIdx > 1,
			ProducerKind: prod,
			StepIndex:    stepIdx,
			RouteID:      routeID,
			EndpointPath: r.URL.Path,
			Model:        parsed.Model,
			RawBody:      append([]byte(nil), raw...),
			Parsed:       parsed,
			SimResult:    res,
		})
		mu.Unlock()
		clk.Advance(2 * time.Second)

		var content []map[string]any
		stopReason := "end_turn"
		if prod != modelcall.ProducerCoordinator || attIdx > 1 {
			content = []map[string]any{{"type": "text", "text": "ok"}}
		} else if n == 1 {
			stopReason = "tool_use"
			content = []map[string]any{{
				"type":  "tool_use",
				"id":    toolUseID,
				"name":  "command",
				"input": map[string]any{"command": "cat huge.txt"},
			}}
		} else {
			content = []map[string]any{{"type": "text", "text": "EXPLICIT_1M_DONE"}}
		}
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          fmt.Sprintf("msg_1m_%d_%d", stepIdx, attIdx),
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
	client := &pc10AnthropicLoopbackClient{
		loopbackURL:  srv.URL,
		policy:       claudePolicy,
		providerID:   explicitRouteID,
		modelID:      explicitModelID,
		windowTokens: explicitWindow,
		bootID:       "pc10-explicit1m-boot1",
		registryFn: func() *llm.Registry {
			if h == nil || h.Sessions == nil || h.Sessions.Manager == nil {
				return nil
			}
			return h.Sessions.Manager.Coordinator.Model.LLMService.Registry
		},
	}
	t.Cleanup(client.CloseIdleConnections)
	h = wiring.BuildForTestAt(t, hostDir, wiring.WithLLMClient(client))
	testutil.FailErr(t, "eagerly register explicit 1m anthropic provider", client.Register())

	// Configure explicit 1M window on the real host limits service.
	explicitCfg := compaction.DefaultCompactionConfig()
	explicitCfg.WindowSource = compaction.WindowSourceExplicit
	explicitCfg.ModelContextWindow = explicitWindow
	h.Sessions.Manager.Limits.SetModelSources(nil, stubContextLookup{{ProviderID: explicitRouteID, Model: explicitModelID}: explicitWindow})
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
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Mode: &askMode, ProviderID: explicitRouteID, Model: explicitModelID}, workspaceDir)
	testutil.FailErr(t, "create explicit 1m session", err)

	ctx, cancel := context.WithTimeout(h.OwnerCtx(t, context.Background()), 45*time.Second)
	defer cancel()

	// Seed legitimate prior conversation history (> 196,608 tokens) in SQLite using
	// 120 distinct equal-length messages (< ChunkTokenThreshold=1800 each) so
	// background chunk compaction does not rewrite them and any missing/duplicate
	// row on the wire is caught immediately.
	priorTail := strings.Repeat("alpha beta gamma delta ", 299) // 6,877 bytes
	priorMsgs := make([]api.Message, 0, 120)
	for i := 0; i < 120; i++ {
		role := api.MessageRoleUser
		if i%2 == 1 {
			role = api.MessageRoleAssistant
		}
		rowTag := fmt.Sprintf("[row-%03d-anchor-marker]", i+1) // 23 bytes -> total 6,900 bytes
		priorMsgs = append(priorMsgs, api.Message{
			ID:      fmt.Sprintf("prior-%03d", i+1),
			Role:    role,
			Content: rowTag + priorTail,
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
		expectedRoute = explicitRouteID
		expectedModel = explicitModelID
		userPrompt    = "Read huge.txt and report its anchors."
		minReadFloor  = 200000 // seeded prior history must remain cache-resident on send 2
	)
	// Derive the EXACT independently scripted eligible history token span using
	// the fixture counter after transcript.Project's documented strings.TrimSpace
	// per-message normalization (120 x 6,899/4 = 206,880 + userPrompt 37/4 = 9 -> 206,889).
	priorHistoryTokens := 0
	for _, m := range priorMsgs {
		toks, cErr := counter.Count(strings.TrimSpace(m.Content))
		testutil.FailErr(t, "count seeded history message tokens", cErr)
		priorHistoryTokens += toks
	}
	promptToks, cErr := counter.Count(strings.TrimSpace(userPrompt))
	testutil.FailErr(t, "count user prompt tokens", cErr)
	priorHistoryTokens += promptToks
	if priorHistoryTokens <= 196608 {
		t.Fatalf("scripted priorHistoryTokens=%d must exceed 196608 floor", priorHistoryTokens)
	}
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

	_, err = h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, userPrompt)
	testutil.FailErr(t, "submit explicit 1m prompt", err)

	// Wait for full workload completion (final assistant message persisted in SQLite)
	// before sealing physical wire receipts.
	settled := false
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		msgs, lErr := h.Store.Transcript.GetMessages(ctx, sess.ID)
		testutil.FailErr(t, "get explicit 1m transcript", lErr)
		for _, m := range msgs {
			if m.Role == api.MessageRoleAssistant && strings.Contains(m.Content, "EXPLICIT_1M_DONE") {
				settled = true
				break
			}
		}
		if settled {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !settled {
		t.Fatal("explicit 1M workload did not settle with final assistant message")
	}

	mu.Lock()
	sends := append([]capturedAnthropicSend(nil), captured...)
	mu.Unlock()
	if len(sends) != 2 {
		t.Fatalf("expected exactly 2 physical wire sends on settled workload, got %d", len(sends))
	}
	// Assert simulator non-rejection and zero wire violations on every captured send.
	for i, s := range sends {
		if s.SimResult == nil || s.SimResult.Rejected || len(s.SimResult.Violations) != 0 {
			t.Fatalf("captured send[%d] (%s#%d) rejected or has wire violations: rejected=%v violations=%+v",
				i, s.CallID, s.AttemptIndex, s.SimResult.Rejected, s.SimResult.Violations)
		}
		if s.CallID == "" {
			t.Fatalf("captured send[%d] missing real dispatch CallID", i)
		}
		if s.RouteID != explicitRouteID || s.EndpointPath != "/messages" || s.Model != explicitModelID {
			t.Fatalf("captured send[%d] unexpected route/endpoint/model: route=%q path=%q model=%q", i, s.RouteID, s.EndpointPath, s.Model)
		}
	}

	// On the SAME captured wire send (send 2, carrying both the >196,608-token history
	// and the truncated huge.txt tool_result):
	send1 := sends[0]
	send2 := sends[1]
	if send1.CallID == send2.CallID {
		t.Fatalf("distinct coordinator turns reused the same dispatch CallID %q", send1.CallID)
	}

	// (a) Legitimate explicit serialized input strictly over 196,608 tokens.
	if send2.SimResult.Bins.TotalInput <= 196608 {
		compCfg := h.Sessions.Manager.Limits.Compaction(ctx, sess)
		t.Fatalf("captured send 2 TotalInput = %d tokens (send1=%d raw1=%d raw2=%d compCfg=%+v), must strictly exceed maxLive 196608",
			send2.SimResult.Bins.TotalInput, send1.SimResult.Bins.TotalInput, len(send1.RawBody), len(send2.RawBody), compCfg)
	}
	// (b) Legal provider/session fit within min(sessionUsable, providerUsableAfterReserve).
	if send2.SimResult.Bins.TotalInput > providerUsableAfterRes {
		t.Fatalf("captured send 2 TotalInput = %d exceeded provider usable input %d", send2.SimResult.Bins.TotalInput, providerUsableAfterRes)
	}
	// (c) Decoded aggregate tool result size <= 524,288 bytes including truncation notice,
	//     paired by the actual host-generated tool_use id.
	matchedID, matchedCmd, blocks, ok := extractAnthropicCommandToolPair(t, send2.RawBody)
	if !ok || len(blocks) == 0 || !strings.Contains(matchedCmd, "huge.txt") {
		t.Fatalf("paired command tool_use/tool_result missing from captured send 2 wire JSON (id=%q cmd=%q ok=%v)", matchedID, matchedCmd, ok)
	}
	aggBytes, validUTF8 := AggregateLogicalToolResultBytes(blocks)
	if !validUTF8 {
		t.Fatal("captured send 2 tool_result contains invalid UTF-8")
	}
	if aggBytes > derivedToolCapBytes {
		t.Fatalf("captured send 2 tool_result = %d bytes, exceeds derived cap %d", aggBytes, derivedToolCapBytes)
	}
	joined := strings.Join(blocks, "")
	if !strings.Contains(joined, startSentinel) {
		t.Fatalf("captured send 2 tool_result missing start sentinel (command output not present)")
	}
	if !strings.Contains(joined, "Code: TOOL_OUTPUT_TRUNCATED") && !strings.Contains(joined, `"truncated":true`) {
		t.Fatalf("captured send 2 tool_result missing truncation notice (neither TOOL_OUTPUT_TRUNCATED nor truncated:true)")
	}
	// (d) Full artifact retrieval from on-disk spill (tool-output/ or structured
	//     CommandProgram.Outputs artifact) preserves both start and end sentinels.
	var recovered []byte
	if spillRel := extractSpillRelPath(joined); spillRel != "" {
		rawSpill, rErr := os.ReadFile(tooloutput.DiskPath(project.HostDataDir(hostDir, sess.ProjectID), spillRel))
		testutil.FailErr(t, "read huge.txt spill artifact", rErr)
		recovered, err = zstdcodec.Decompress(rawSpill)
		testutil.FailErr(t, "decompress huge.txt spill artifact", err)
	} else {
		persisted, pErr := h.Store.Transcript.GetMessages(ctx, sess.ID)
		testutil.FailErr(t, "get explicit 1m persisted transcript", pErr)
		var outPath string
		for _, m := range persisted {
			if m.Role == api.MessageRoleTool && m.ToolResult != nil && m.ToolResult.CommandProgram != nil {
				for _, o := range m.ToolResult.CommandProgram.Outputs {
					if strings.TrimSpace(o.OutputPath) != "" {
						outPath = strings.TrimSpace(o.OutputPath)
						break
					}
				}
			}
			if outPath != "" {
				break
			}
		}
		if outPath == "" {
			t.Fatalf("captured send 2 tool_result missing spill path and CommandProgram.Outputs artifact path")
		}
		if !strings.Contains(joined, outPath) && !strings.Contains(joined, "output:stdout") {
			t.Fatalf("captured send 2 tool_result did not expose native output locator (%q / output:stdout)", outPath)
		}
		diskPath := outPath
		if strings.HasPrefix(outPath, "$output/") {
			tctx, bErr := h.Sessions.Manager.ToolContext.Build(ctx, sess, "coordinator", inject.Machine{})
			testutil.FailErr(t, "build session tool context for $output locator", bErr)
			if strings.TrimSpace(tctx.Host.SessionOutputDir) == "" {
				t.Fatal("session ToolContext missing SessionOutputDir for $output locator")
			}
			diskPath = filepath.Join(tctx.Host.SessionOutputDir, strings.TrimPrefix(outPath, "$output/"))
		} else if !filepath.IsAbs(diskPath) {
			diskPath = filepath.Join(project.HostDataDir(hostDir, sess.ProjectID), diskPath)
		}
		rawArtifact, rErr := os.ReadFile(diskPath)
		testutil.FailErr(t, "read huge.txt command output artifact", rErr)
		if decompressed, dErr := zstdcodec.Decompress(rawArtifact); dErr == nil {
			recovered = decompressed
		} else {
			recovered = rawArtifact
		}
	}
	if !strings.Contains(string(recovered), startSentinel) || !strings.Contains(string(recovered), endSentinel) {
		t.Fatalf("recalled huge.txt spill missing start/end sentinels (len=%d)", len(recovered))
	}
	if len(recovered) <= derivedToolCapBytes {
		t.Fatalf("recalled huge.txt spill len=%d must exceed inline cap %d", len(recovered), derivedToolCapBytes)
	}

	// Verify every intended scripted row (120 distinct seeded prior messages + user
	// prompt) reached the Anthropic adapter in exact order and role on BOTH sends
	// before declaring a full history cache read.
	verifyOrderedSeededWireRows := func(label string, rawBody []byte) {
		var wire struct {
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		testutil.FailErr(t, "unmarshal "+label+" wire messages", json.Unmarshal(rawBody, &wire))
		wantCount := len(priorMsgs) + 1
		if len(wire.Messages) < wantCount {
			t.Fatalf("%s wire messages = %d, want at least %d", label, len(wire.Messages), wantCount)
		}
		extractMsgText := func(raw json.RawMessage) string {
			var s string
			if json.Unmarshal(raw, &s) == nil {
				return s
			}
			var blks []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			testutil.FailErr(t, "unmarshal message content blocks", json.Unmarshal(raw, &blks))
			var sb strings.Builder
			for _, b := range blks {
				if b.Type == "text" {
					sb.WriteString(b.Text)
				}
			}
			return sb.String()
		}
		for i, want := range priorMsgs {
			got := wire.Messages[i]
			if got.Role != string(want.Role) {
				t.Fatalf("%s msg[%d] role = %q, want %q", label, i, got.Role, want.Role)
			}
			gotText := extractMsgText(got.Content)
			wantText := strings.TrimSpace(want.Content)
			if gotText != wantText {
				t.Fatalf("%s msg[%d] text mismatch (len got=%d want=%d, prefix got=%q want=%q)",
					label, i, len(gotText), len(wantText), gotText[:min(40, len(gotText))], wantText[:min(40, len(wantText))])
			}
		}
		promptMsg := wire.Messages[len(priorMsgs)]
		// Anthropic merges consecutive user messages (the user prompt block plus
		// host orientation/board blocks) into one user turn; verify the first text
		// block matches the exact scripted userPrompt.
		firstTextBlock := func(raw json.RawMessage) string {
			var s string
			if json.Unmarshal(raw, &s) == nil {
				return s
			}
			var blks []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			testutil.FailErr(t, "unmarshal prompt content blocks", json.Unmarshal(raw, &blks))
			for _, b := range blks {
				if b.Type == "text" {
					return b.Text
				}
			}
			return ""
		}
		if promptMsg.Role != string(api.MessageRoleUser) || firstTextBlock(promptMsg.Content) != userPrompt {
			t.Fatalf("%s prompt msg[%d] = (role=%q firstText=%q), want (user, %q)",
				label, len(priorMsgs), promptMsg.Role, firstTextBlock(promptMsg.Content), userPrompt)
		}
	}
	verifyOrderedSeededWireRows("send1", send1.RawBody)
	verifyOrderedSeededWireRows("send2", send2.RawBody)

	// Prove standing and history tier hits on send 2 strictly from matched "read"
	// intervals in simRes.Intervals against the exact independently derived end of
	// the scripted eligible prefix (standingEnd + priorHistoryTokens), never letting
	// a candidate-placed earlier marker shrink the interval proof.
	standingEnd1 := standingSectionEnd(send1.Parsed)
	expectedHistoryEnd := standingEnd1 + priorHistoryTokens
	if standingEnd1 <= 0 || expectedHistoryEnd <= standingEnd1 {
		t.Fatalf("send 1 boundaries invalid: standingEnd=%d expectedHistoryEnd=%d", standingEnd1, expectedHistoryEnd)
	}
	send2TierHits := proveTierHitsFromIntervals(send2.SimResult.Intervals, standingEnd1, expectedHistoryEnd)
	if !send2TierHits["standing"] || !send2TierHits["history"] {
		t.Fatalf("send 2 interval proof failed: tierHits=%+v standingEnd=%d expectedHistoryEnd=%d intervals=%+v",
			send2TierHits, standingEnd1, expectedHistoryEnd, send2.SimResult.Intervals)
	}
	// Negative control: a read interval ending even 1 token short of the exact
	// scripted eligible history end must fail the history tier proof.
	earlyIntervals := append([]promptcachesim.IntervalRecord(nil), send2.SimResult.Intervals...)
	for i := range earlyIntervals {
		if earlyIntervals[i].Bin == "read" && earlyIntervals[i].EndTokens >= expectedHistoryEnd {
			earlyIntervals[i].EndTokens = expectedHistoryEnd - 1
		}
	}
	earlyHits := proveTierHitsFromIntervals(earlyIntervals, standingEnd1, expectedHistoryEnd)
	if earlyHits["history"] {
		t.Fatalf("negative control failed: early read end (%d) must not satisfy expectedHistoryEnd (%d)",
			expectedHistoryEnd-1, expectedHistoryEnd)
	}

	// Map real dispatch CallIDs to scripted logical slots without aliasing
	// extra helpers or retries; any unmapped CallID stays raw and fails I18.
	slotByCallID := map[string]string{
		send1.CallID: "explicit1m-coord-01",
		send2.CallID: "explicit1m-coord-02",
	}
	toObservations := func(rawSends []capturedAnthropicSend) []CandidateStepObservation {
		out := make([]CandidateStepObservation, 0, len(rawSends))
		for _, s := range rawSends {
			logicalID, mapped := slotByCallID[s.CallID]
			if !mapped {
				logicalID = s.CallID
			}
			var toolSizes []int
			var tierHits map[string]bool
			if s.CallID == send2.CallID && s.AttemptIndex == 1 {
				toolSizes = []int{aggBytes}
				tierHits = send2TierHits
			}
			out = append(out, CandidateStepObservation{
				LogicalID:              logicalID,
				AttemptIndex:           s.AttemptIndex,
				IsRetry:                s.IsRetry,
				StepIndex:              s.StepIndex,
				CallID:                 s.CallID,
				ProducerKind:           s.ProducerKind,
				Route:                  s.RouteID,
				Model:                  s.Model,
				Bins:                   s.SimResult.Bins,
				TierHits:               tierHits,
				SerializedInputTokens:  s.SimResult.Bins.TotalInput,
				LogicalToolResultBytes: toolSizes,
				MaxToolResultBytes:     derivedToolCapBytes,
			})
		}
		return out
	}

	// (e) Qualify the actual observed wire receipts against the pre-declared reference.
	candObs := toObservations(sends)
	oracleRep := EvaluateWorkloadCost("explicit_1m_live_wire", preDeclaredRef, candObs)
	if len(oracleRep.Violations) != 0 {
		t.Fatalf("observed wire receipts failed pre-declared reference: %+v", oracleRep.Violations)
	}

	// (f) Negative control 1: inject an extra helper send THROUGH THE REAL CAPTURE
	//     BOUNDARY (ScreenOutbound -> Anthropic adapter -> loopback server) and
	//     prove EvaluateWorkloadCost locates it against the unchanged pre-declared reference.
	helperReq := modelcall.CompletionRequest{
		Model: expectedModel,
		Messages: []api.Message{{
			ID:      "helper-title-msg",
			Role:    api.MessageRoleUser,
			Content: "Generate a short title for this session.",
		}},
		Debug: modelcall.RequestDebug{
			ProducerKind: modelcall.ProducerSessionTitle,
			Purpose:      "session_title",
			CallID:       "injected-helper-title-call",
		},
	}
	_, err = client.Complete(ctx, helperReq)
	testutil.FailErr(t, "dispatch injected helper through real capture boundary", err)

	mu.Lock()
	sendsAfterHelper := append([]capturedAnthropicSend(nil), captured...)
	mu.Unlock()
	if len(sendsAfterHelper) != 3 {
		t.Fatalf("expected 3 captured physical sends after helper injection, got %d", len(sendsAfterHelper))
	}
	helperCapture := sendsAfterHelper[2]
	if helperCapture.SimResult.Rejected || len(helperCapture.SimResult.Violations) != 0 {
		t.Fatalf("injected helper send had simulator violations: %+v", helperCapture.SimResult.Violations)
	}
	helperRep := EvaluateWorkloadCost("explicit_1m_captured_extra_helper", preDeclaredRef, toObservations(sendsAfterHelper))
	if !helperRep.HasViolation("I18", "extra_auxiliary_call") {
		t.Fatalf("captured extra helper must fail I18/extra_auxiliary_call against unchanged reference, got %+v", helperRep.Violations)
	}

	// (g) Negative control 2: inject a physical retry of send 2 THROUGH THE REAL
	//     CAPTURE BOUNDARY (same CallID as send 2 -> AttemptIndex=2, IsRetry=true)
	//     and prove EvaluateWorkloadCost locates it against the unchanged reference.
	retryReq := modelcall.CompletionRequest{
		Model: expectedModel,
		Messages: []api.Message{{
			ID:      "retry-msg",
			Role:    api.MessageRoleUser,
			Content: "Retry send 2 payload.",
		}},
		Debug: modelcall.RequestDebug{
			ProducerKind: modelcall.ProducerCoordinator,
			CallID:       send2.RawCallID, // same logical dispatch identity -> AttemptIndex 2!
		},
	}
	_, err = client.Complete(ctx, retryReq)
	testutil.FailErr(t, "dispatch injected retry through real capture boundary", err)

	mu.Lock()
	sendsAfterRetry := append([]capturedAnthropicSend(nil), captured...)
	mu.Unlock()
	if len(sendsAfterRetry) != 4 {
		t.Fatalf("expected 4 captured physical sends after retry injection, got %d", len(sendsAfterRetry))
	}
	retryCapture := sendsAfterRetry[3]
	if retryCapture.AttemptIndex != 2 || !retryCapture.IsRetry {
		t.Fatalf("injected retry must capture AttemptIndex=2 IsRetry=true, got attempt=%d retry=%v", retryCapture.AttemptIndex, retryCapture.IsRetry)
	}
	// Evaluate clean 2 sends + the real captured retry attempt 2 against unchanged preDeclaredRef.
	onlyRetryStream := []capturedAnthropicSend{sends[0], sends[1], retryCapture}
	retryRep := EvaluateWorkloadCost("explicit_1m_captured_retry", preDeclaredRef, toObservations(onlyRetryStream))
	if !retryRep.HasViolation("I18", "extra_auxiliary_call") {
		t.Fatalf("captured retry attempt 2 must fail I18/extra_auxiliary_call against unchanged reference, got %+v", retryRep.Violations)
	}

	// (h) Negative control 3: inject a cold rewrite on send 2 against the unchanged
	//     pre-declared reference and prove write-TTL, read-floor, tier-hit, and cost fail.
	withColdRewrite := append([]CandidateStepObservation(nil), candObs...)
	coldBins := promptcachesim.BillingBins{
		TotalInput: send2.SimResult.Bins.TotalInput,
		Read:       0,
		WriteByTTL: map[time.Duration]int{5 * time.Minute: send2.SimResult.Bins.Read + send2.SimResult.Bins.WriteByTTL[5*time.Minute]},
		Uncached:   send2.SimResult.Bins.Uncached,
	}
	withColdRewrite[1].Bins = coldBins
	withColdRewrite[1].TierHits = proveTierHitsFromIntervals(
		[]promptcachesim.IntervalRecord{{StartTokens: 0, EndTokens: coldBins.TotalInput, Bin: "write", TTL: 5 * time.Minute}},
		standingEnd1, expectedHistoryEnd,
	)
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

// TestPC10CorrelationIndependenceAndCredentialRotationIsolation proves that:
//  1. Changing loopback correlation metadata alone (same route, same stable
//     credential) preserves x-api-key, ControlCapture.CredentialGeneration, and
//     provider cache hits (correlation never perturbs cache identity).
//  2. Rotating the actual provider credential (apiKey) changes both x-api-key
//     and ControlCapture.CredentialGeneration, isolating bridge/cache identity
//     across distinct credentials.
func TestPC10CorrelationIndependenceAndCredentialRotationIsolation(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	clk := promptcachesim.NewFakeClock(t0)
	sim := promptcachesim.NewSimulator(clk)
	counter := promptcachesim.NewFixtureCounter("pc10-cred-iso", func(s string) int { return max(1, len(s)/4) })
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
	var observedKeys []string
	var observedReads []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		apiKey := r.Header.Get("x-api-key")
		parsed, pErr := promptcachesim.ParseAnthropicRequest(raw, claudeProf, counter, promptcachesim.ParseOptions{HasVolatileTail: true})
		if pErr != nil {
			http.Error(w, pErr.Error(), http.StatusBadRequest)
			return
		}
		res, sErr := sim.Simulate(promptcachesim.SimRequest{
			Profile: claudeProf,
			Namespace: promptcachesim.Namespace{
				RouteID:      "pc10-cred-iso-route",
				Model:        parsed.Model,
				AccountScope: apiKey, // real credential scopes provider residency
			},
			Counter: counter,
			Parsed:  parsed,
		})
		if sErr != nil {
			http.Error(w, sErr.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		observedKeys = append(observedKeys, apiKey)
		observedReads = append(observedReads, res.Bins.Read)
		mu.Unlock()
		clk.Advance(2 * time.Second)
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          "msg_cred_iso",
			"type":        "message",
			"role":        "assistant",
			"model":       "claude-sonnet-4-6",
			"content":     []map[string]any{{"type": "text", "text": "ok"}},
			"stop_reason": "end_turn",
			"usage": map[string]any{
				"input_tokens":                res.Bins.Uncached,
				"output_tokens":               8,
				"cache_read_input_tokens":     res.Bins.Read,
				"cache_creation_input_tokens": res.Bins.TotalWrites(),
			},
		})
	}))
	defer srv.Close()

	makeReq := func(callID string) modelcall.CompletionRequest {
		thinkOff := false
		return modelcall.CompletionRequest{
			Model:            "claude-sonnet-4-6",
			ThinkingOverride: &modelcall.ThinkingOverride{Enabled: &thinkOff},
			ControlCapture:   &modelcall.RequestControlCapture{},
			Debug: modelcall.RequestDebug{
				SessionID:    "pc10-cred-iso-sess",
				AgentType:    "coordinator",
				ProducerKind: modelcall.ProducerCoordinator,
				CallID:       callID,
			},
			Messages: []api.Message{
				{Role: api.MessageRoleSystem, Content: strings.Repeat("standing policy block ", 500), PromptCacheBreakpoint: api.PromptCacheTierStanding},
				{Role: api.MessageRoleUser, Content: "canonical history turn", PromptCacheBreakpoint: api.PromptCacheTierHistory},
				{Role: api.MessageRoleUser, Content: "volatile tail"},
			},
		}
	}

	// 1. Same stable credential ("fixture-key-v1"), two distinct correlation tokens ->
	//    identical x-api-key, identical CredentialGeneration, warm cache hit on call 2.
	p1 := anthropic.New("pc10-cred-iso-route", srv.URL, "fixture-key-v1", []modelinfo.Entry{{ID: "claude-sonnet-4-6", ContextLength: 131072}}).
		WithPromptCache(claudePolicy).
		WithHTTPClient(&http.Client{Transport: &correlationRoundTripper{base: http.DefaultTransport}})
	t.Cleanup(p1.CloseIdleConnections)

	req1 := makeReq("call-1")
	ctx1 := withWireCorrelation(context.Background(), wireCorrelation{logicalID: "boot1:call-1", producer: modelcall.ProducerCoordinator, step: 1, routeID: "pc10-cred-iso-route"})
	_, err := p1.Complete(ctx1, req1)
	testutil.FailErr(t, "call 1 with key v1", err)

	req2 := makeReq("call-2")
	ctx2 := withWireCorrelation(context.Background(), wireCorrelation{logicalID: "boot1:call-2-different-corr", producer: modelcall.ProducerCoordinator, step: 2, routeID: "pc10-cred-iso-route"})
	_, err = p1.Complete(ctx2, req2)
	testutil.FailErr(t, "call 2 with key v1 and different correlation", err)

	gen1 := req1.ControlCapture.CredentialGeneration()
	gen2 := req2.ControlCapture.CredentialGeneration()
	if gen1 == "" || gen1 != gen2 {
		t.Fatalf("correlation change altered CredentialGeneration: %q vs %q", gen1, gen2)
	}

	// 2. Rotated actual credential ("fixture-key-v2") -> distinct x-api-key,
	//    distinct CredentialGeneration, and 0 cross-credential cache reads.
	p2 := anthropic.New("pc10-cred-iso-route", srv.URL, "fixture-key-v2", []modelinfo.Entry{{ID: "claude-sonnet-4-6", ContextLength: 131072}}).
		WithPromptCache(claudePolicy).
		WithHTTPClient(&http.Client{Transport: &correlationRoundTripper{base: http.DefaultTransport}})
	t.Cleanup(p2.CloseIdleConnections)

	req3 := makeReq("call-3")
	ctx3 := withWireCorrelation(context.Background(), wireCorrelation{logicalID: "boot1:call-3", producer: modelcall.ProducerCoordinator, step: 3, routeID: "pc10-cred-iso-route"})
	_, err = p2.Complete(ctx3, req3)
	testutil.FailErr(t, "call 3 with rotated key v2", err)

	gen3 := req3.ControlCapture.CredentialGeneration()
	if gen3 == "" || gen3 == gen1 {
		t.Fatalf("rotated credential did not change CredentialGeneration: %q vs %q", gen1, gen3)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(observedKeys) != 3 || observedKeys[0] != "fixture-key-v1" || observedKeys[1] != "fixture-key-v1" || observedKeys[2] != "fixture-key-v2" {
		t.Fatalf("unexpected observed x-api-key sequence: %v", observedKeys)
	}
	if observedReads[1] <= 0 {
		t.Fatalf("same credential with changed correlation must hit cache, got read=%d", observedReads[1])
	}
	if observedReads[2] != 0 {
		t.Fatalf("rotated credential must not share cache with prior credential, got read=%d", observedReads[2])
	}
}
