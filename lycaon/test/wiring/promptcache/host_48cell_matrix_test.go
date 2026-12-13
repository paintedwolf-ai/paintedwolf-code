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
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/promptcachesim"
	"github.com/lycaon/lycaon/test/wiring"
)

type host48WindowSpec struct {
	ID           string
	WindowTokens int
	WindowSource string
}

var host48WindowSpecs = []host48WindowSpec{
	{ID: "32k_auto", WindowTokens: 32768, WindowSource: compaction.WindowSourceAuto},
	{ID: "32k_explicit", WindowTokens: 32768, WindowSource: compaction.WindowSourceExplicit},
	{ID: "131k_auto", WindowTokens: 131072, WindowSource: compaction.WindowSourceAuto},
	{ID: "131k_explicit", WindowTokens: 131072, WindowSource: compaction.WindowSourceExplicit},
	{ID: "1m_auto", WindowTokens: 1048576, WindowSource: compaction.WindowSourceAuto},
	{ID: "1m_explicit", WindowTokens: 1048576, WindowSource: compaction.WindowSourceExplicit},
}

var host48Workloads = []string{
	"implementation_long",
	"review_short",
	"worker_fanout",
	"restart_mid_session",
}

var host48Routes = []string{
	"automatic_prefix",
	"direct_claude",
}

// pc03AnthropicCorrelatingProvider registers one stable Anthropic provider on
// LLMService.Registry and encodes per-request correlation into the loopback URL
// path without mutating req.Model or sharing mutable state across workers.
type pc03AnthropicCorrelatingProvider struct {
	*anthropic.Provider
	loopbackURL string
	routeID     string
	modelID     string
	window      int
	bootID      string
	policy      providerprofile.PromptCachePolicy
	seq         *atomic.Int64
}

func (p *pc03AnthropicCorrelatingProvider) delegateFor(ctx context.Context, req modelcall.CompletionRequest) (*anthropic.Provider, error) {
	prodKind, err := resolveProductionProducerKind(ctx, req)
	if err != nil {
		return nil, err
	}
	callID := strings.TrimSpace(req.Debug.CallID)
	if callID == "" {
		return nil, fmt.Errorf("missing production dispatch CallID (producer=%s purpose=%q)", prodKind, req.Debug.Purpose)
	}
	step := int(p.seq.Add(1))
	bootPrefix := strings.TrimSpace(p.bootID)
	if bootPrefix == "" {
		bootPrefix = "boot1"
	}
	token := fmt.Sprintf("%s%s|%s|%d|%s|%s",
		corrTokenPrefix, bootPrefix+":"+callID, prodKind, step, p.routeID, strings.TrimSpace(req.Debug.SessionID))
	subURL := strings.TrimRight(p.loopbackURL, "/") + "/corr/" + url.PathEscape(token)
	return anthropic.New(p.routeID, subURL, "fixture-anthropic-key", []modelinfo.Entry{{ID: p.modelID, ContextLength: p.window}}).
		WithPromptCache(p.policy), nil
}

func (p *pc03AnthropicCorrelatingProvider) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	sub, err := p.delegateFor(ctx, req)
	if err != nil {
		return nil, err
	}
	return sub.Complete(ctx, req)
}

func (p *pc03AnthropicCorrelatingProvider) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	sub, err := p.delegateFor(ctx, req)
	if err != nil {
		return nil, err
	}
	return sub.Stream(ctx, req)
}

func extractAnthropicPathCorrelation(r *http.Request) (lid string, prod modelcall.SessionProducerKind, stepIdx int, routeID, sessionID, endpointPath string) {
	endpointPath = r.URL.Path
	if strings.HasPrefix(r.URL.Path, "/corr/") {
		rest := strings.TrimPrefix(r.URL.Path, "/corr/")
		if slash := strings.Index(rest, "/"); slash > 0 {
			escaped := rest[:slash]
			endpointPath = rest[slash:]
			if raw, err := url.PathUnescape(escaped); err == nil && strings.HasPrefix(raw, corrTokenPrefix) {
				parts := strings.SplitN(strings.TrimPrefix(raw, corrTokenPrefix), "|", 5)
				if len(parts) >= 3 {
					lid = parts[0]
					prod = modelcall.SessionProducerKind(parts[1])
					stepIdx, _ = strconv.Atoi(parts[2])
					if len(parts) >= 4 {
						routeID = parts[3]
					}
					if len(parts) == 5 {
						sessionID = parts[4]
					}
					return lid, prod, stepIdx, routeID, sessionID, endpointPath
				}
			}
		}
	}
	lid, prod, stepIdx, routeID, sessionID = extractRequestCorrelationWithSession(r)
	return lid, prod, stepIdx, routeID, sessionID, endpointPath
}

func registerHost48Route(
	t *testing.T,
	h *wiring.Harness,
	routeKind, loopbackURL, routeID, modelID, bootID string,
	winSpec host48WindowSpec,
	maxIterations int,
) *re04ScreenedLoopbackClient {
	t.Helper()
	if routeKind == "automatic_prefix" {
		client := &re04ScreenedLoopbackClient{
			loopbackURL:  loopbackURL,
			policy:       providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheAutomaticPrefix},
			providerID:   routeID,
			modelID:      modelID,
			windowTokens: winSpec.WindowTokens,
			bootID:       bootID,
			registryFn: func() *llm.Registry {
				if h == nil || h.Sessions == nil || h.Sessions.Manager == nil {
					return nil
				}
				return h.Sessions.Manager.Coordinator.Model.LLMService.Registry
			},
		}
		client.RegisterEager(t, h, winSpec.WindowSource, maxIterations)
		return client
	}

	// Direct Claude route: register one stable Anthropic provider eagerly.
	t.Setenv("LYCAON_LLM_MOCK", "")
	t.Setenv("LYCAON_LLM_MANUAL", "")
	prevUtility := llm.SetUtilityCallsPolicy(llm.UtilityCallsDisabled)
	t.Cleanup(func() { llm.SetUtilityCallsPolicy(prevUtility) })

	reg := h.Sessions.Manager.Coordinator.Model.LLMService.Registry
	if reg == nil {
		t.Fatal("fail-closed: host llm.Registry unavailable during eager Anthropic registration")
	}
	claudePolicy := providerprofile.PromptCachePolicy{
		Profile: "anthropic",
		Mode:    providerprofile.PromptCacheExplicitBreakpoints,
		Lifetime: providerprofile.PromptCacheLifetime{
			Standing: providerprofile.CacheDuration(time.Hour),
			History:  providerprofile.CacheDuration(5 * time.Minute),
		},
	}
	baseProv := anthropic.New(routeID, loopbackURL, "fixture-anthropic-key", []modelinfo.Entry{{ID: modelID, ContextLength: winSpec.WindowTokens}}).
		WithPromptCache(claudePolicy)
	var seq atomic.Int64
	wrapped := &pc03AnthropicCorrelatingProvider{
		Provider:    baseProv,
		loopbackURL: loopbackURL,
		routeID:     routeID,
		modelID:     modelID,
		window:      winSpec.WindowTokens,
		bootID:      bootID,
		policy:      claudePolicy,
		seq:         &seq,
	}
	testutil.FailErr(t, "register stable Anthropic loopback provider "+routeID, reg.Register(wrapped))
	if policyStore := h.Sessions.Manager.Coordinator.Model.LLMService.Policy; policyStore != nil {
		testutil.FailErr(t, "bind global model policy to Anthropic loopback route", policyStore.PutGlobal(llm.ModelPolicy{
			Coordinator: llm.ModelRef{ProviderID: routeID, Model: modelID},
			AgentPool: llm.AgentPool{
				Selection: llm.PoolSelectionFirst,
				Models:    []llm.ModelRef{{ProviderID: routeID, Model: modelID}},
			},
		}))
	}
	compCfg := compaction.DefaultCompactionConfig()
	compCfg.WindowSource = winSpec.WindowSource
	compCfg.ModelContextWindow = winSpec.WindowTokens
	h.Sessions.Manager.Limits.SetMaxIterations(maxIterations)
	if winSpec.WindowSource == compaction.WindowSourceExplicit {
		h.Sessions.Manager.Limits.SetModelSources(nil, reg)
		h.Sessions.Manager.Limits.SetFallback(staticCompactionSource{cfg: compCfg})
	} else {
		h.Sessions.Manager.Limits.SetModelSources(h.Sessions.Manager.Coordinator.Model.LLMService.Policy, reg)
		h.Sessions.Manager.Limits.SetFallback(nil)
	}
	return &re04ScreenedLoopbackClient{
		loopbackURL:  loopbackURL,
		policy:       claudePolicy,
		providerID:   routeID,
		modelID:      modelID,
		windowTokens: winSpec.WindowTokens,
		bootID:       bootID,
	}
}

func writeAnthropicToolOrTextResponse(w http.ResponseWriter, rawReq []byte, msgID string, res *promptcachesim.SimResult, calls []openAIToolCallSpec, text string) {
	isStream := strings.Contains(string(rawReq), `"stream":true`)
	stopReason := "end_turn"
	if len(calls) > 0 {
		stopReason = "tool_use"
	}
	usage := map[string]any{
		"input_tokens":                max(1, res.Bins.Uncached),
		"cache_creation_input_tokens": res.Bins.Write5m + res.Bins.Write1h,
		"cache_read_input_tokens":     res.Bins.Read,
		"output_tokens":               24,
	}
	if isStream {
		w.Header().Set("content-type", "text/event-stream")
		startFrame, _ := json.Marshal(map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id":      msgID,
				"type":    "message",
				"role":    "assistant",
				"model":   res.Model,
				"content": []any{},
				"usage":   usage,
			},
		})
		_, _ = fmt.Fprintf(w, "event: message_start\ndata: %s\n\n", startFrame)
		if len(calls) > 0 {
			for idx, c := range calls {
				rawArgs, _ := json.Marshal(c.Args)
				bStart, _ := json.Marshal(map[string]any{
					"type":  "content_block_start",
					"index": idx,
					"content_block": map[string]any{
						"type":  "tool_use",
						"id":    c.ID,
						"name":  c.Name,
						"input": map[string]any{},
					},
				})
				bDelta, _ := json.Marshal(map[string]any{
					"type":  "content_block_delta",
					"index": idx,
					"delta": map[string]any{
						"type":         "input_json_delta",
						"partial_json": string(rawArgs),
					},
				})
				bStop, _ := json.Marshal(map[string]any{"type": "content_block_stop", "index": idx})
				_, _ = fmt.Fprintf(w, "event: content_block_start\ndata: %s\n\nevent: content_block_delta\ndata: %s\n\nevent: content_block_stop\ndata: %s\n\n", bStart, bDelta, bStop)
			}
		} else {
			bStart, _ := json.Marshal(map[string]any{
				"type":          "content_block_start",
				"index":         0,
				"content_block": map[string]any{"type": "text", "text": ""},
			})
			bDelta, _ := json.Marshal(map[string]any{
				"type":  "content_block_delta",
				"index": 0,
				"delta": map[string]any{"type": "text_delta", "text": text},
			})
			bStop, _ := json.Marshal(map[string]any{"type": "content_block_stop", "index": 0})
			_, _ = fmt.Fprintf(w, "event: content_block_start\ndata: %s\n\nevent: content_block_delta\ndata: %s\n\nevent: content_block_stop\ndata: %s\n\n", bStart, bDelta, bStop)
		}
		mDelta, _ := json.Marshal(map[string]any{
			"type":  "message_delta",
			"delta": map[string]any{"stop_reason": stopReason},
			"usage": map[string]any{"output_tokens": 24},
		})
		_, _ = fmt.Fprintf(w, "event: message_delta\ndata: %s\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", mDelta)
		return
	}

	w.Header().Set("content-type", "application/json")
	var content []map[string]any
	if len(calls) > 0 {
		for _, c := range calls {
			content = append(content, map[string]any{
				"type":  "tool_use",
				"id":    c.ID,
				"name":  c.Name,
				"input": c.Args,
			})
		}
	} else {
		content = []map[string]any{{"type": "text", "text": text}}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":          msgID,
		"type":        "message",
		"role":        "assistant",
		"model":       res.Model,
		"stop_reason": stopReason,
		"content":     content,
		"usage":       usage,
	})
}

func extractAnthropicRecallToolTarget(raw []byte) (string, int64, error) {
	var wire struct {
		Messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Type      string          `json:"type"`
				ID        string          `json:"id"`
				Name      string          `json:"name"`
				ToolUseID string          `json:"tool_use_id"`
				Content   json.RawMessage `json:"content"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return "", 0, fmt.Errorf("decode anthropic recall wire: %w", err)
	}
	var recallID string
	for i := len(wire.Messages) - 1; i >= 0; i-- {
		if wire.Messages[i].Role != "assistant" {
			continue
		}
		for j := len(wire.Messages[i].Content) - 1; j >= 0; j-- {
			b := wire.Messages[i].Content[j]
			if b.Type == "tool_use" && b.Name == "recall" && b.ID != "" {
				recallID = b.ID
				break
			}
		}
		if recallID != "" {
			break
		}
	}
	if recallID == "" {
		return "", 0, fmt.Errorf("no prior anthropic assistant recall tool_use found")
	}
	var pairedText string
	found := false
	for i := len(wire.Messages) - 1; i >= 0; i-- {
		for _, b := range wire.Messages[i].Content {
			if b.Type == "tool_result" && b.ToolUseID == recallID {
				if err := json.Unmarshal(b.Content, &pairedText); err != nil {
					pairedText = string(b.Content)
				}
				found = true
				break
			}
		}
		if found {
			break
		}
	}
	if !found {
		return "", 0, fmt.Errorf("no paired anthropic tool_result for recall %q", recallID)
	}
	start := strings.Index(pairedText, "{")
	if start < 0 {
		return "", 0, fmt.Errorf("paired anthropic recall result has no JSON payload")
	}
	var payload struct {
		History *struct {
			Entries []struct {
				Role   string `json:"role"`
				Record *struct {
					MessageID string `json:"message_id"`
					SourceSeq int64  `json:"source_seq"`
				} `json:"record_request"`
			} `json:"entries"`
		} `json:"history"`
	}
	if err := json.NewDecoder(strings.NewReader(pairedText[start:])).Decode(&payload); err != nil || payload.History == nil {
		return "", 0, fmt.Errorf("decode paired anthropic recall history payload: %v", err)
	}
	type coord struct {
		id  string
		seq int64
	}
	var matches []coord
	for _, e := range payload.History.Entries {
		if e.Role != "tool" || e.Record == nil || e.Record.MessageID == "" || e.Record.SourceSeq <= 0 {
			continue
		}
		matches = append(matches, coord{id: e.Record.MessageID, seq: e.Record.SourceSeq})
	}
	if len(matches) != 1 {
		return "", 0, fmt.Errorf("expected 1 anthropic recall tool record_request, got %d", len(matches))
	}
	return matches[0].id, matches[0].seq, nil
}

func extractAnthropicPairedToolResultContent(raw []byte, expectedToolName string) (string, bool) {
	var wire struct {
		Messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Type      string          `json:"type"`
				ID        string          `json:"id"`
				Name      string          `json:"name"`
				ToolUseID string          `json:"tool_use_id"`
				Content   json.RawMessage `json:"content"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return "", false
	}
	var callID string
	for i := len(wire.Messages) - 1; i >= 0; i-- {
		if wire.Messages[i].Role != "assistant" {
			continue
		}
		for j := len(wire.Messages[i].Content) - 1; j >= 0; j-- {
			b := wire.Messages[i].Content[j]
			if b.Type == "tool_use" && b.Name == expectedToolName && b.ID != "" {
				callID = b.ID
				break
			}
		}
		if callID != "" {
			break
		}
	}
	if callID == "" {
		return "", false
	}
	for i := len(wire.Messages) - 1; i >= 0; i-- {
		for _, b := range wire.Messages[i].Content {
			if b.Type == "tool_result" && b.ToolUseID == callID {
				var text string
				if err := json.Unmarshal(b.Content, &text); err != nil {
					text = string(b.Content)
				}
				return text, true
			}
		}
	}
	return "", false
}

func resolveAnthropicWorkerBriefFromUserMessages(raw []byte) (jobID, filePath, anchor string, err error) {
	var wire struct {
		Messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"messages"`
	}
	if uErr := json.Unmarshal(raw, &wire); uErr != nil {
		return "", "", "", fmt.Errorf("decode anthropic worker wire: %w", uErr)
	}
	var userBuf strings.Builder
	for _, m := range wire.Messages {
		if m.Role != "user" {
			continue
		}
		for _, b := range m.Content {
			if b.Type == "text" {
				userBuf.WriteString(b.Text)
				userBuf.WriteByte('\n')
			}
		}
	}
	userText := userBuf.String()
	type spec struct{ jobID, filePath, anchor string }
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
		return "", "", "", fmt.Errorf("ambiguous or missing anthropic worker brief (matched=%d)", len(matched))
	}
	return matched[0].jobID, matched[0].filePath, matched[0].anchor, nil
}

func countCompletionsByRole(attempts []ObservedWireAttempt) HostWorkloadCompletionCounts {
	var out HostWorkloadCompletionCounts
	for _, a := range attempts {
		switch a.ProducerKind {
		case modelcall.ProducerCoordinator:
			out.Coordinator++
		case modelcall.ProducerWorker:
			out.Workers++
		default:
			out.Helpers++
		}
	}
	return out
}

// expectedDirectClaudeHostOutcome determines the exact required outcome for
// direct_claude cells on this branch without ever relaxing the strict wire
// simulator: pre-PC07 branches emit RequestMarker=true and MUST produce the
// exact top_level_marker_covers_volatile_tail refusal; post-PC07/PC11 branches
// emit RequestMarker=false and MUST pass positively.
func expectedDirectClaudeHostOutcome() HostWorkloadCellOutcome {
	claudePolicy := providerprofile.PromptCachePolicy{
		Profile: "anthropic",
		Mode:    providerprofile.PromptCacheExplicitBreakpoints,
		Lifetime: providerprofile.PromptCacheLifetime{
			Standing: providerprofile.CacheDuration(time.Hour),
			History:  providerprofile.CacheDuration(5 * time.Minute),
		},
	}
	proj := providerwire.ProjectPromptCache(modelcall.CompletionRequest{
		Model: "claude-sonnet-4-6",
		Messages: []api.Message{
			{Role: api.MessageRoleSystem, Content: "standing policy"},
			{Role: api.MessageRoleUser, Content: "probe"},
		},
	}, claudePolicy, modelinfo.Capabilities{})
	if proj.RequestMarker {
		return HostCellOutcomeExpectedPrePC07Refusal
	}
	return HostCellOutcomePassedPositive
}

// isExactPrePC07VolatileTailRefusal returns true ONLY when the strict simulator
// rejected the request with ErrWireViolation and every recorded violation is
// exclusively "top_level_marker_covers_volatile_tail" (no other or mixed rules).
func isExactPrePC07VolatileTailRefusal(res *promptcachesim.SimResult, sErr error) bool {
	if !errors.Is(sErr, promptcachesim.ErrWireViolation) || res == nil || len(res.Violations) == 0 {
		return false
	}
	for _, v := range res.Violations {
		if v.Code != "top_level_marker_covers_volatile_tail" {
			return false
		}
	}
	return true
}

func runHost48Cell(t *testing.T, cfg ConfigBudgetSnapshot, workload string, winSpec host48WindowSpec, routeKind string) HostWorkloadCellInventory {
	t.Helper()
	cellID := fmt.Sprintf("%s/%s/%s", workload, winSpec.ID, routeKind)
	inv := HostWorkloadCellInventory{
		CellID:     cellID,
		Workload:   workload,
		WindowMode: winSpec.ID,
		Route:      routeKind,
		Outcome:    HostCellOutcomeFailed,
	}

	routeID := fmt.Sprintf("pc03-h48-%s-%s-%s", workload, winSpec.ID, routeKind)
	modelID := "gpt-5.4"
	allowedPath := "/chat/completions"
	if routeKind == "direct_claude" {
		modelID = "claude-sonnet-4-6"
		allowedPath = "/messages"
	}

	t0 := time.Date(2026, 12, 13, 19, 0, 0, 0, time.UTC)
	clk := promptcachesim.NewFakeClock(t0)
	sim := promptcachesim.NewSimulator(clk)
	counter := promptcachesim.NewFixtureCounter("pc03-h48-"+cellID, func(s string) int { return max(1, len(s)/4) })

	oaiPolicy := providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheAutomaticPrefix}
	oaiProf := promptcachesim.ResolveProfile(oaiPolicy, promptcachesim.GrammarOpenAIChat, "gpt-5.4", promptcachesim.WithResidency(pc03OpenAIResidency()))
	claudePolicy := providerprofile.PromptCachePolicy{
		Profile: "anthropic",
		Mode:    providerprofile.PromptCacheExplicitBreakpoints,
		Lifetime: providerprofile.PromptCacheLifetime{
			Standing: providerprofile.CacheDuration(time.Hour),
			History:  providerprofile.CacheDuration(5 * time.Minute),
		},
	}
	claudeProf := promptcachesim.ResolveProfile(claudePolicy, promptcachesim.GrammarAnthropicMessages, "claude-sonnet-4-6")

	simulateWire := func(raw []byte, hdr http.Header, actualRouteID string) (*promptcachesim.SimResult, error) {
		if routeKind == "direct_claude" {
			return simulateAnthropicWireStrict(sim, raw, claudeProf, counter, promptcachesim.ParseOptions{HasVolatileTail: true}, actualRouteID, routeID, modelID)
		}
		return simulateOpenAIWireStrict(sim, raw, hdr, oaiProf, counter, actualRouteID, routeID, modelID)
	}
	writeResp := func(w http.ResponseWriter, raw []byte, id string, res *promptcachesim.SimResult, calls []openAIToolCallSpec, text string) {
		if routeKind == "direct_claude" {
			writeAnthropicToolOrTextResponse(w, raw, id, res, calls, text)
			return
		}
		writeOpenAIMultiToolOrTextResponse(w, raw, id, res, calls, text)
	}
	extractRecallTarget := func(raw []byte) (string, int64, error) {
		if routeKind == "direct_claude" {
			return extractAnthropicRecallToolTarget(raw)
		}
		return extractRecallToolTarget(raw)
	}
	verifyWireRecall := func(raw []byte, sentinel string) bool {
		if routeKind == "direct_claude" {
			txt, ok := extractAnthropicPairedToolResultContent(raw, "recall")
			return ok && strings.Contains(txt, sentinel)
		}
		_, ok := verifyLastWireToolCallPairing(raw, "recall", sentinel)
		return ok
	}

	var prePC07RefusalMu sync.Mutex
	var prePC07Refusal string
	recordPrePC07 := func(res *promptcachesim.SimResult, sErr error) {
		if routeKind == "direct_claude" && isExactPrePC07VolatileTailRefusal(res, sErr) {
			prePC07RefusalMu.Lock()
			if prePC07Refusal == "" {
				prePC07Refusal = sErr.Error()
			}
			prePC07RefusalMu.Unlock()
		}
	}
	checkPrePC07Refusal := func(submitErr error) bool {
		prePC07RefusalMu.Lock()
		reason := prePC07Refusal
		prePC07RefusalMu.Unlock()
		if routeKind != "direct_claude" || reason == "" {
			return false
		}
		if submitErr == nil {
			t.Fatalf("%s: direct_claude recorded pre-PC07 refusal %q but Submissions.Prompt returned nil", cellID, reason)
		}
		if gotWrites := sim.Evict(promptcachesim.Namespace{RouteID: routeID, Model: modelID}); gotWrites != 0 {
			t.Fatalf("%s: pre-PC07 direct_claude refusal must write 0 simulator cache entries, got %d", cellID, gotWrites)
		}
		inv.Outcome = HostCellOutcomeExpectedPrePC07Refusal
		inv.RefusalReason = reason
		return true
	}

	switch workload {
	case "implementation_long", "review_short":
		readTurns := 4
		if workload == "implementation_long" && winSpec.ID == "1m_explicit" {
			readTurns = 35
		}
		totalCalls := readTurns + 3 // reads + step1 recall + step2 recall + final answer
		inv.DeclaredPhysicalSends = totalCalls + 1
		hiddenSentinel := fmt.Sprintf("HIDDEN_H48_%s_%s", strings.ToUpper(workload), strings.ToUpper(winSpec.ID))
		anchorPrefix := "H48Anchor"

		var mu sync.Mutex
		coordCalls := 0
		totalCacheReads := 0
		var step2Err string
		var finalTurnWire []byte
		var attempts []ObservedWireAttempt

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			lid, prod, stepIdx, gotRouteID, _, ep := extractAnthropicPathCorrelation(r)
			res, sErr := simulateWire(raw, r.Header, gotRouteID)
			if sErr != nil {
				recordPrePC07(res, sErr)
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
				Route:        ep,
				RouteID:      gotRouteID,
				Model:        res.Model,
				EndpointPath: ep,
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
				writeResp(w, raw, fmt.Sprintf("msg_h48_u_%d", stepIdx), res, nil, "H48 session")
			case n <= readTurns:
				writeResp(w, raw, fmt.Sprintf("msg_h48_%d", stepIdx), res, []openAIToolCallSpec{{
					ID:   fmt.Sprintf("call_h48_%02d", n),
					Name: "command",
					Args: map[string]any{"command": fmt.Sprintf("cat pkg/mod%02d.go", n)},
				}}, "")
			case n == readTurns+1:
				writeResp(w, raw, fmt.Sprintf("msg_h48_%d", stepIdx), res, []openAIToolCallSpec{{
					ID:   fmt.Sprintf("call_h48_rec_idx_%02d", n),
					Name: "recall",
					Args: map[string]any{
						"history": map[string]any{
							"through_ord": 400,
							"search":      anchorPrefix + "01",
						},
					},
				}}, "")
			case n == readTurns+2:
				msgID, sourceSeq, tErr := extractRecallTarget(raw)
				if tErr != nil {
					mu.Lock()
					step2Err = tErr.Error()
					mu.Unlock()
					http.Error(w, tErr.Error(), http.StatusBadRequest)
					return
				}
				writeResp(w, raw, fmt.Sprintf("msg_h48_%d", stepIdx), res, []openAIToolCallSpec{{
					ID:   fmt.Sprintf("call_h48_rec_body_%02d", n),
					Name: "recall",
					Args: map[string]any{
						"history": map[string]any{
							"through_ord": 400,
							"message_id":  msgID,
							"source_seq":  sourceSeq,
							"format":      "record",
							"body_runes":  4096,
						},
					},
				}}, "")
			default:
				writeResp(w, raw, fmt.Sprintf("msg_h48_%d", stepIdx), res, nil, fmt.Sprintf("H48 %s/%s complete.", workload, winSpec.ID))
			}
		}))
		t.Cleanup(srv.Close)

		storeDir := t.TempDir()
		wiring.CleanupBundledRuntime(t, filepath.Join(storeDir, "config"))
		h := wiring.BuildForTestAt(t, storeDir)
		client := registerHost48Route(t, h, routeKind, srv.URL, routeID, modelID, "h48-"+cellID, winSpec, totalCalls+10)

		workspaceDir := t.TempDir()
		testutil.FailErr(t, "mkdir pkg", os.MkdirAll(filepath.Join(workspaceDir, "pkg"), 0o700))
		filler := ""
		if workload == "implementation_long" && winSpec.ID == "1m_explicit" {
			filler = strings.Repeat("// explicit 1M matrix evidence payload line for sustained transcript growth\n", 310)
		}
		for i := 1; i <= readTurns; i++ {
			hiddenLine := ""
			if i == 1 {
				hiddenLine = fmt.Sprintf("const hiddenH48 = %q\n", hiddenSentinel)
			}
			body := fmt.Sprintf("package h48pkg\n\n// source: pkg/mod%02d.go\nfunc %s%02d() string { return \"v-%02d\" }\n%s%s", i, anchorPrefix, i, i, hiddenLine, filler)
			testutil.FailErr(t, fmt.Sprintf("write pkg/mod%02d.go", i), os.WriteFile(filepath.Join(workspaceDir, "pkg", fmt.Sprintf("mod%02d.go", i)), []byte(body), 0o600))
		}

		askMode := api.SessionModeAsk
		sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Mode: &askMode, ProviderID: client.providerID, Model: client.modelID}, workspaceDir)
		testutil.FailErr(t, "create session", err)

		ctx, cancel := context.WithTimeout(h.OwnerCtx(t, context.Background()), 180*time.Second)
		defer cancel()
		verifySessionAndPlannerBinding(t, ctx, h, sess.ID, client, winSpec.WindowSource)

		promptText := fmt.Sprintf("Inspect pkg/mod01.go through pkg/mod%02d.go and recover %s01 via recall.", readTurns, anchorPrefix)
		_, submitErr := h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, promptText)
		if checkPrePC07Refusal(submitErr) {
			return inv
		}
		testutil.FailErr(t, "submit prompt", submitErr)

		msgs := waitForAssistantText(t, ctx, h, sess.ID, fmt.Sprintf("H48 %s/%s complete", workload, winSpec.ID), 60*time.Second)

		mu.Lock()
		observed := append([]ObservedWireAttempt(nil), attempts...)
		reads := totalCacheReads
		wireFinal := append([]byte(nil), finalTurnWire...)
		gotStep2Err := step2Err
		mu.Unlock()

		if routeKind == "automatic_prefix" {
			verifyTwoStepRecallRecovery(t, cellID, msgs, wireFinal, hiddenSentinel, "mod01.go", gotStep2Err)
		} else if gotStep2Err != "" || !verifyWireRecall(wireFinal, hiddenSentinel) {
			t.Fatalf("%s direct_claude recall verification failed (step2Err=%q)", cellID, gotStep2Err)
		}
		if reads == 0 {
			t.Fatalf("%s expected warm prompt-cache reads > 0", cellID)
		}
		if workload == "implementation_long" && winSpec.ID == "1m_explicit" {
			testutil.FailErr(t, cellID+" explicit 1M above auto cap", verifyExplicitCellExceededAutoCap(observed, cfg.MaxLiveBudgetTokens))
			inv.ExplicitCapProven = true
		}

		maxPerSend := winSpec.WindowTokens
		manifest := AllowanceManifest{
			WorkloadID:   workload,
			WindowCellID: winSpec.ID,
			SendInventory: []ProducerOccurrenceAllowance{
				{Kind: modelcall.ProducerCoordinator, Purpose: "turn", ExpectedAttempts: totalCalls, ExpectedSends: totalCalls, MaxInputTokensPerSend: maxPerSend, BudgetSource: "compaction.yaml"},
				{Kind: modelcall.ProducerSessionTitle, Purpose: "session_title", ExpectedAttempts: 1, ExpectedSends: 1, MaxInputTokensPerSend: maxPerSend, BudgetSource: "route_residual_capacity"},
			},
		}
		rep := ReconcileObservedAttempts(manifest, observed, ReconcileOptions{
			AllowedRoutes:      []string{allowedPath},
			AllowedRouteIDs:    []string{routeID},
			AllowedModels:      []string{modelID},
			EnforceExactCounts: true,
		})
		if len(rep.Violations) > 0 {
			t.Fatalf("%s reconciliation failed: %v", cellID, rep.Violations)
		}
		inv.Outcome = HostCellOutcomePassedPositive
		inv.ActualHostCompletions = countCompletionsByRole(observed)
		inv.ReachedWork.FilesRead = readTurns
		inv.RecallEvidence = HostWorkloadRecallEvidence{
			Step1IndexOK:           true,
			Step2RecordOK:          true,
			SentinelVerifiedOnWire: true,
			SourceVerified:         true,
		}
		return inv

	case "worker_fanout":
		const expectedCoordSends = 2
		const expectedWorkerSends = 6
		const expectedSendsPerJob = 2
		inv.DeclaredPhysicalSends = expectedCoordSends + expectedWorkerSends + 1
		expectedHiddenByJob := map[string]string{
			"worker_a": "HIDDEN_WORKER_A_9101",
			"worker_b": "HIDDEN_WORKER_B_9202",
			"worker_c": "HIDDEN_WORKER_C_9303",
		}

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
		releaseHandlers := make(chan struct{})
		var releaseOnce sync.Once
		workloadCtx, workloadCancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer workloadCancel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			lid, prod, stepIdx, gotRouteID, workerSessionID, ep := extractAnthropicPathCorrelation(r)
			res, sErr := simulateWire(raw, r.Header, gotRouteID)
			if sErr != nil {
				recordPrePC07(res, sErr)
				http.Error(w, sErr.Error(), http.StatusBadRequest)
				return
			}
			sum := sha256.Sum256(raw)

			if prod == modelcall.ProducerWorker {
				if workerSessionID == "" {
					http.Error(w, "missing worker child SessionID", http.StatusBadRequest)
					return
				}
				shouldWait := false
				mu.Lock()
				inFlightDistinct[workerSessionID]++
				if len(inFlightDistinct) > peakDistinctWorkers {
					peakDistinctWorkers = len(inFlightDistinct)
				}
				if len(inFlightDistinct) >= 2 {
					overlapOnce.Do(func() { close(overlapAchieved) })
				} else if firstOverlapSessionID == "" {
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
					select {
					case <-overlapAchieved:
					case <-r.Context().Done():
						http.Error(w, "overlap barrier aborted: request context canceled", http.StatusRequestTimeout)
						return
					case <-workloadCtx.Done():
						http.Error(w, "overlap barrier aborted: workload deadline expired", http.StatusGatewayTimeout)
						return
					case <-releaseHandlers:
						http.Error(w, "overlap barrier aborted: cleanup released handler", http.StatusServiceUnavailable)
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
				Route:        ep,
				RouteID:      gotRouteID,
				Model:        res.Model,
				EndpointPath: ep,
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
					taskA := wiring.TaskToolArgs(orchestration.ProfileRepoResearcher, "Inspect worker_a.go and report WorkerAnchorA.")
					taskA["name"] = "worker-a"
					taskB := wiring.TaskToolArgs(orchestration.ProfileRepoResearcher, "Inspect worker_b.go and report WorkerAnchorB.")
					taskB["name"] = "worker-b"
					taskC := wiring.TaskToolArgs(orchestration.ProfileRepoResearcher, "Inspect worker_c.go and report WorkerAnchorC.")
					taskC["name"] = "worker-c"
					writeResp(w, raw, fmt.Sprintf("msg_wf_%d", stepIdx), res, []openAIToolCallSpec{
						{ID: "call_wf_a", Name: "task", Args: taskA},
						{ID: "call_wf_b", Name: "task", Args: taskB},
						{ID: "call_wf_c", Name: "task", Args: taskC},
					}, "")
				} else {
					writeResp(w, raw, fmt.Sprintf("msg_wf_%d", stepIdx), res, nil, "H48 worker fanout complete.")
				}
			case modelcall.ProducerWorker:
				var jobID, filePath, anchor string
				var bErr error
				if routeKind == "direct_claude" {
					jobID, filePath, anchor, bErr = resolveAnthropicWorkerBriefFromUserMessages(raw)
				} else {
					jobID, filePath, anchor, bErr = resolveWorkerBriefFromUserMessages(raw)
				}
				if bErr != nil {
					http.Error(w, bErr.Error(), http.StatusBadRequest)
					return
				}
				mu.Lock()
				jobSends[jobID]++
				sendsForJob := jobSends[jobID]
				if routeKind == "direct_claude" {
					if cmdOut, ok := extractAnthropicPairedToolResultContent(raw, "command"); ok {
						jobPayloads[jobID] = cmdOut
					}
				} else if cmdOut, ok := extractPairedWireToolResultContent(raw, "command"); ok {
					jobPayloads[jobID] = cmdOut
				}
				mu.Unlock()
				if sendsForJob == 1 {
					writeResp(w, raw, fmt.Sprintf("msg_w_%s_%d", jobID, stepIdx), res, []openAIToolCallSpec{{
						ID:   fmt.Sprintf("call_w_%s_%d", jobID, stepIdx),
						Name: "command",
						Args: map[string]any{"command": "cat " + filePath},
					}}, "")
				} else {
					writeResp(w, raw, fmt.Sprintf("msg_w_%s_%d", jobID, stepIdx), res, []openAIToolCallSpec{{
						ID:   fmt.Sprintf("call_w_%s_done_%d", jobID, stepIdx),
						Name: "complete_leg",
						Args: map[string]any{
							"leg_status":     "complete",
							"brief":          fmt.Sprintf("Inspected %s and verified %s.", filePath, anchor),
							"objectives_met": []string{"inspect " + filePath},
						},
					}}, "")
				}
			default:
				writeResp(w, raw, fmt.Sprintf("msg_wf_u_%d", stepIdx), res, nil, "H48 worker fanout")
			}
		}))
		t.Cleanup(srv.Close)
		t.Cleanup(func() {
			releaseOnce.Do(func() { close(releaseHandlers) })
			workloadCancel()
		})

		storeDir := t.TempDir()
		wiring.CleanupBundledRuntime(t, filepath.Join(storeDir, "config"))
		h := wiring.BuildForTestAt(t, storeDir)
		client := registerHost48Route(t, h, routeKind, srv.URL, routeID, modelID, "h48-"+cellID, winSpec, 30)
		h.Start(t)

		workspaceDir := t.TempDir()
		testutil.FailErr(t, "write worker_a.go", os.WriteFile(filepath.Join(workspaceDir, "worker_a.go"), []byte("package wf\n\nfunc WorkerAnchorA() string { return \"HIDDEN_WORKER_A_9101\" }\n"), 0o600))
		testutil.FailErr(t, "write worker_b.go", os.WriteFile(filepath.Join(workspaceDir, "worker_b.go"), []byte("package wf\n\nfunc WorkerAnchorB() string { return \"HIDDEN_WORKER_B_9202\" }\n"), 0o600))
		testutil.FailErr(t, "write worker_c.go", os.WriteFile(filepath.Join(workspaceDir, "worker_c.go"), []byte("package wf\n\nfunc WorkerAnchorC() string { return \"HIDDEN_WORKER_C_9303\" }\n"), 0o600))

		agentMode := api.SessionModeAgent
		sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{
			Mode:       &agentMode,
			Posture:    api.SessionPostureBuild,
			ProviderID: client.providerID,
			Model:      client.modelID,
		}, workspaceDir)
		testutil.FailErr(t, "create build session", err)

		ctx := h.OwnerCtx(t, workloadCtx)
		h.SeedProgress(t, ctx, sess.ID)
		verifySessionAndPlannerBinding(t, ctx, h, sess.ID, client, winSpec.WindowSource)
		_, submitErr := h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "Fan out 3 parallel researcher workers to inspect worker_a.go, worker_b.go, and worker_c.go.")
		if checkPrePC07Refusal(submitErr) {
			return inv
		}
		testutil.FailErr(t, "submit worker fanout prompt", submitErr)

		var drainWG sync.WaitGroup
		drainErrs := make([]error, 3)
		for i := 0; i < 3; i++ {
			drainWG.Add(1)
			go func(idx int) {
				defer drainWG.Done()
				drainErrs[idx] = wiring.DrainPendingWorkerJobs(ctx, h, sess.ProjectID, sess.ID)
			}(i)
		}
		drainWG.Wait()
		for i, dErr := range drainErrs {
			testutil.FailErr(t, fmt.Sprintf("DrainPendingWorkerJobs[%d]", i), dErr)
		}
		waitForAssistantText(t, ctx, h, sess.ID, "H48 worker fanout complete", 30*time.Second)

		mu.Lock()
		observed := append([]ObservedWireAttempt(nil), captured...)
		reads := totalCacheReads
		peak := peakDistinctWorkers
		gotSends := make(map[string]int, len(jobSends))
		for k, v := range jobSends {
			gotSends[k] = v
		}
		gotPayloads := make(map[string]string, len(jobPayloads))
		for k, v := range jobPayloads {
			gotPayloads[k] = v
		}
		mu.Unlock()

		if peak < 2 {
			t.Fatalf("%s expected concurrent worker overlap >= 2, got %d", cellID, peak)
		}
		if reads == 0 {
			t.Fatalf("%s expected warm prompt-cache reads > 0", cellID)
		}
		testutil.FailErr(t, cellID+" worker payloads", verifyWorkerFanoutResults(gotSends, gotPayloads, expectedSendsPerJob, expectedHiddenByJob))
		var completedJobs int
		_ = h.DB.QueryRowContext(ctx, "SELECT count(*) FROM worker_jobs WHERE parent_session_id = ? AND status = 'complete'", sess.ID).Scan(&completedJobs)
		if completedJobs != 3 {
			t.Fatalf("%s durable worker_jobs complete = %d, want 3", cellID, completedJobs)
		}

		manifest := AllowanceManifest{
			WorkloadID:   workload,
			WindowCellID: winSpec.ID,
			SendInventory: []ProducerOccurrenceAllowance{
				{Kind: modelcall.ProducerCoordinator, Purpose: "turn", ExpectedAttempts: expectedCoordSends, ExpectedSends: expectedCoordSends, MaxInputTokensPerSend: winSpec.WindowTokens, BudgetSource: "compaction.yaml"},
				{Kind: modelcall.ProducerWorker, Purpose: "turn", ExpectedAttempts: expectedWorkerSends, ExpectedSends: expectedWorkerSends, MaxInputTokensPerSend: winSpec.WindowTokens, BudgetSource: "compaction.yaml"},
				{Kind: modelcall.ProducerSessionTitle, Purpose: "session_title", ExpectedAttempts: 1, ExpectedSends: 1, MaxInputTokensPerSend: winSpec.WindowTokens, BudgetSource: "route_residual_capacity"},
			},
		}
		rep := ReconcileObservedAttempts(manifest, observed, ReconcileOptions{
			AllowedRoutes:      []string{allowedPath},
			AllowedRouteIDs:    []string{routeID},
			AllowedModels:      []string{modelID},
			EnforceExactCounts: true,
		})
		if len(rep.Violations) > 0 {
			t.Fatalf("%s reconciliation failed: %v", cellID, rep.Violations)
		}
		inv.Outcome = HostCellOutcomePassedPositive
		inv.ActualHostCompletions = countCompletionsByRole(observed)
		inv.ReachedWork.FilesRead = 3
		inv.ReachedWork.WorkerJobsCompleted = completedJobs
		return inv

	case "restart_mid_session":
		const boot1Calls = 3 // 2 reads + checkpoint
		const totalCalls = 7 // + 1 read + step1 recall + step2 recall + final answer
		inv.DeclaredPhysicalSends = totalCalls + 1
		hiddenSentinel := fmt.Sprintf("HIDDEN_H48_RESTART_%s", strings.ToUpper(winSpec.ID))

		var mu sync.Mutex
		coordCalls := 0
		firstPostRestartRead := 0
		var step2Err string
		var finalTurnWire []byte
		var attempts []ObservedWireAttempt

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			lid, prod, stepIdx, gotRouteID, _, ep := extractAnthropicPathCorrelation(r)
			res, sErr := simulateWire(raw, r.Header, gotRouteID)
			if sErr != nil {
				recordPrePC07(res, sErr)
				http.Error(w, sErr.Error(), http.StatusBadRequest)
				return
			}
			sum := sha256.Sum256(raw)
			mu.Lock()
			if prod == modelcall.ProducerCoordinator {
				coordCalls++
				if coordCalls == boot1Calls+1 {
					firstPostRestartRead = res.Bins.Read
				}
				if coordCalls == totalCalls {
					finalTurnWire = append([]byte(nil), raw...)
				}
			}
			n := coordCalls
			attempts = append(attempts, ObservedWireAttempt{
				TransportID:  lid,
				Route:        ep,
				RouteID:      gotRouteID,
				Model:        res.Model,
				EndpointPath: ep,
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
				writeResp(w, raw, fmt.Sprintf("msg_rb_u_%d", stepIdx), res, nil, "H48 restart session")
			case n < boot1Calls:
				writeResp(w, raw, fmt.Sprintf("msg_rb_%d", stepIdx), res, []openAIToolCallSpec{{
					ID:   fmt.Sprintf("call_rb_%02d", n),
					Name: "command",
					Args: map[string]any{"command": fmt.Sprintf("cat pkg/mod%02d.go", n)},
				}}, "")
			case n == boot1Calls:
				writeResp(w, raw, fmt.Sprintf("msg_rb_%d", stepIdx), res, nil, "H48 boot1 checkpoint persisted.")
			case n == boot1Calls+1:
				writeResp(w, raw, fmt.Sprintf("msg_rb_%d", stepIdx), res, []openAIToolCallSpec{{
					ID:   fmt.Sprintf("call_rb_%02d", n),
					Name: "command",
					Args: map[string]any{"command": "cat pkg/mod03.go"},
				}}, "")
			case n == totalCalls-2:
				writeResp(w, raw, fmt.Sprintf("msg_rb_%d", stepIdx), res, []openAIToolCallSpec{{
					ID:   fmt.Sprintf("call_rb_rec_idx_%02d", n),
					Name: "recall",
					Args: map[string]any{
						"history": map[string]any{
							"through_ord": 200,
							"search":      "H48RestartAnchor01",
						},
					},
				}}, "")
			case n == totalCalls-1:
				msgID, sourceSeq, tErr := extractRecallTarget(raw)
				if tErr != nil {
					mu.Lock()
					step2Err = tErr.Error()
					mu.Unlock()
					http.Error(w, tErr.Error(), http.StatusBadRequest)
					return
				}
				writeResp(w, raw, fmt.Sprintf("msg_rb_%d", stepIdx), res, []openAIToolCallSpec{{
					ID:   fmt.Sprintf("call_rb_rec_body_%02d", n),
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
				writeResp(w, raw, fmt.Sprintf("msg_rb_%d", stepIdx), res, nil, "H48 post-restart session complete.")
			}
		}))
		t.Cleanup(srv.Close)

		storeDir := t.TempDir()
		wiring.CleanupBundledRuntime(t, filepath.Join(storeDir, "config"))
		workspaceDir := t.TempDir()
		testutil.FailErr(t, "mkdir pkg", os.MkdirAll(filepath.Join(workspaceDir, "pkg"), 0o700))
		for i := 1; i <= 3; i++ {
			hiddenLine := ""
			if i == 1 {
				hiddenLine = fmt.Sprintf("const hiddenH48Restart = %q\n", hiddenSentinel)
			}
			body := fmt.Sprintf("package h48rb\n\n// source: pkg/mod%02d.go\nfunc H48RestartAnchor%02d() string { return \"rb-%02d\" }\n%s", i, i, i, hiddenLine)
			testutil.FailErr(t, fmt.Sprintf("write pkg/mod%02d.go", i), os.WriteFile(filepath.Join(workspaceDir, "pkg", fmt.Sprintf("mod%02d.go", i)), []byte(body), 0o600))
		}

		var sessID string
		boot1OK := false
		prePC07Done := false
		t.Run("boot1", func(t *testing.T) {
			h1 := wiring.BuildForTestAt(t, storeDir)
			c1 := registerHost48Route(t, h1, routeKind, srv.URL, routeID, modelID, "h48-"+cellID+"-b1", winSpec, 20)
			askMode := api.SessionModeAsk
			sess, err := h1.CreateHarnessSession(t, api.CreateSessionRequest{Mode: &askMode, ProviderID: c1.providerID, Model: c1.modelID}, workspaceDir)
			testutil.FailErr(t, "create session", err)
			sessID = sess.ID
			ctx, cancel := context.WithTimeout(h1.OwnerCtx(t, context.Background()), 60*time.Second)
			defer cancel()
			verifySessionAndPlannerBinding(t, ctx, h1, sessID, c1, winSpec.WindowSource)
			_, submitErr := h1.Sessions.Manager.Submissions.Prompt(ctx, sessID, "Inspect pkg/mod01.go and pkg/mod02.go before restart.")
			if checkPrePC07Refusal(submitErr) {
				prePC07Done = true
				return
			}
			testutil.FailErr(t, "submit boot1 prompt", submitErr)
			waitForAssistantText(t, ctx, h1, sessID, "H48 boot1 checkpoint persisted", 30*time.Second)
			boot1OK = true
		})
		if prePC07Done {
			return inv
		}
		if !boot1OK || sessID == "" {
			t.Fatalf("%s: aborting boot2 because boot1 failed", cellID)
		}

		h2 := wiring.BuildForTestAt(t, storeDir)
		c2 := registerHost48Route(t, h2, routeKind, srv.URL, routeID, modelID, "h48-"+cellID+"-b2", winSpec, 20)
		ctx, cancel := context.WithTimeout(h2.OwnerCtx(t, context.Background()), 60*time.Second)
		defer cancel()
		verifySessionAndPlannerBinding(t, ctx, h2, sessID, c2, winSpec.WindowSource)
		_, submitErr := h2.Sessions.Manager.Submissions.Prompt(ctx, sessID, "Continue after restart, inspect pkg/mod03.go, and recover H48RestartAnchor01.")
		testutil.FailErr(t, "submit boot2 prompt", submitErr)
		msgs := waitForAssistantText(t, ctx, h2, sessID, "H48 post-restart session complete", 30*time.Second)

		mu.Lock()
		observed := append([]ObservedWireAttempt(nil), attempts...)
		firstRead := firstPostRestartRead
		wireFinal := append([]byte(nil), finalTurnWire...)
		gotStep2Err := step2Err
		mu.Unlock()

		if firstRead == 0 {
			t.Fatalf("%s expected warm prompt-cache hit on Boot 2 first coordinator dispatch", cellID)
		}
		if routeKind == "automatic_prefix" {
			verifyTwoStepRecallRecovery(t, cellID, msgs, wireFinal, hiddenSentinel, "mod01.go", gotStep2Err)
		} else if gotStep2Err != "" || !verifyWireRecall(wireFinal, hiddenSentinel) {
			t.Fatalf("%s direct_claude post-restart recall failed (step2Err=%q)", cellID, gotStep2Err)
		}

		manifest := AllowanceManifest{
			WorkloadID:   workload,
			WindowCellID: winSpec.ID,
			SendInventory: []ProducerOccurrenceAllowance{
				{Kind: modelcall.ProducerCoordinator, Purpose: "turn", ExpectedAttempts: totalCalls, ExpectedSends: totalCalls, MaxInputTokensPerSend: winSpec.WindowTokens, BudgetSource: "compaction.yaml"},
				{Kind: modelcall.ProducerSessionTitle, Purpose: "session_title", ExpectedAttempts: 1, ExpectedSends: 1, MaxInputTokensPerSend: winSpec.WindowTokens, BudgetSource: "route_residual_capacity"},
			},
		}
		rep := ReconcileObservedAttempts(manifest, observed, ReconcileOptions{
			AllowedRoutes:      []string{allowedPath},
			AllowedRouteIDs:    []string{routeID},
			AllowedModels:      []string{modelID},
			EnforceExactCounts: true,
		})
		if len(rep.Violations) > 0 {
			t.Fatalf("%s reconciliation failed: %v", cellID, rep.Violations)
		}
		inv.Outcome = HostCellOutcomePassedPositive
		inv.ActualHostCompletions = countCompletionsByRole(observed)
		inv.ReachedWork.FilesRead = 3
		inv.ReachedWork.RestartBootsComplete = 2
		inv.RecallEvidence = HostWorkloadRecallEvidence{
			Step1IndexOK:           true,
			Step2RecordOK:          true,
			SentinelVerifiedOnWire: true,
			SourceVerified:         true,
		}
		return inv
	}

	t.Fatalf("unsupported workload %q", workload)
	return inv
}

// TestPC03Host48CellWorkloadMatrix executes all 48 host-driven workload cells
// (4 workloads × 6 window/mode cells × 2 routes) through real wiring.BuildForTestAt,
// production routing, SQLite persistence, and strict promptcachesim verification,
// emitting a structured Host48CellInventorySummary for PC11 qualification.
func TestPC03Host48CellWorkloadMatrix(t *testing.T) {
	cfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "LoadConfigBudgetSnapshot", err)

	wantDirectClaude := expectedDirectClaudeHostOutcome()

	var mu sync.Mutex
	inventories := make([]HostWorkloadCellInventory, 0, 48)

	for _, workload := range host48Workloads {
		workload := workload
		t.Run(workload, func(t *testing.T) {
			for _, winSpec := range host48WindowSpecs {
				winSpec := winSpec
				t.Run(winSpec.ID, func(t *testing.T) {
					for _, routeKind := range host48Routes {
						routeKind := routeKind
						t.Run(routeKind, func(t *testing.T) {
							inv := runHost48Cell(t, cfg, workload, winSpec, routeKind)
							wantOutcome := HostCellOutcomePassedPositive
							if routeKind == "direct_claude" {
								wantOutcome = wantDirectClaude
							}
							if inv.Outcome != wantOutcome {
								t.Fatalf("%s outcome = %q, want exact %q (refusal=%q)",
									inv.CellID, inv.Outcome, wantOutcome, inv.RefusalReason)
							}
							mu.Lock()
							inventories = append(inventories, inv)
							mu.Unlock()
						})
					}
				})
			}
		})
	}

	mu.Lock()
	summary := BuildHost48CellInventorySummary(inventories)
	mu.Unlock()

	rawJSON, err := summary.MarshalJSONSummary()
	testutil.FailErr(t, "marshal 48-cell host inventory", err)
	t.Logf("PC03 Host 48-Cell Inventory Summary:\n%s", rawJSON)

	if outPath := strings.TrimSpace(os.Getenv("PC03_HOST_48CELL_INVENTORY_OUT")); outPath != "" {
		testutil.FailErr(t, "write PC03_HOST_48CELL_INVENTORY_OUT", os.WriteFile(outPath, []byte(rawJSON+"\n"), 0o600))
	}

	// Enforce exact 48-cell completeness and exact per-route counts on full runs.
	if summary.TotalCells == 48 {
		windowIDs := make([]string, len(host48WindowSpecs))
		for i, w := range host48WindowSpecs {
			windowIDs[i] = w.ID
		}
		testutil.FailErr(t, "ValidateComplete48Cells", summary.ValidateComplete48Cells(host48Workloads, windowIDs, host48Routes))
		wantPositive := 48
		wantRefusals := 0
		if wantDirectClaude == HostCellOutcomeExpectedPrePC07Refusal {
			wantPositive = 24
			wantRefusals = 24
		}
		if summary.PassedPositive != wantPositive || summary.ExpectedPrePC07Refusals != wantRefusals || summary.Failed != 0 {
			t.Fatalf("host 48-cell matrix counts = (positive=%d pre_pc07_refusal=%d failed=%d), want (%d, %d, 0)",
				summary.PassedPositive, summary.ExpectedPrePC07Refusals, summary.Failed, wantPositive, wantRefusals)
		}
	}
}
