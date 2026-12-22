package promptcache

import (
	"bytes"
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
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/decide/decidetest"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerhttp"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/promptcachesim"
	"github.com/lycaon/lycaon/test/wiring"
)

// prePC07BranchExpectsDirectClaudeRefusal is an explicit branch-level expected
// outcome policy independent of the code under test: true on standalone
// pre-PC07 branches (PC03) where Anthropic's legacy top-level cache_control
// triggers the exact top_level_marker_covers_volatile_tail refusal; false on
// integrated post-PC07/PC11 branches where all 48 cells must pass positively.
const prePC07BranchExpectsDirectClaudeRefusal = false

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
	client      *http.Client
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
	sub := anthropic.New(p.routeID, subURL, "fixture-anthropic-key", []modelinfo.Entry{{ID: p.modelID, ContextLength: p.window}}).
		WithPromptCache(p.policy)
	if p.client != nil {
		sub = sub.WithHTTPClient(p.client)
	}
	return sub, nil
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
	rawPath := r.URL.EscapedPath()
	endpointPath = r.URL.Path
	if strings.HasPrefix(rawPath, "/corr/") {
		rest := strings.TrimPrefix(rawPath, "/corr/")
		if slash := strings.Index(rest, "/"); slash > 0 {
			escaped := rest[:slash]
			if unescEndpoint, err := url.PathUnescape(rest[slash:]); err == nil {
				endpointPath = unescEndpoint
			} else {
				endpointPath = rest[slash:]
			}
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

func TestPC03AnthropicPathCorrelationRoundTripWithSlashes(t *testing.T) {
	wantLID := "review_short/32k_auto/direct_claude:call-1"
	wantProd := modelcall.ProducerCoordinator
	wantStep := 3
	wantRoute := "pc03-48-review_short-32k_auto-direct_claude"
	wantSess := "sess-abc-123"
	token := fmt.Sprintf("%s%s|%s|%d|%s|%s", corrTokenPrefix, wantLID, wantProd, wantStep, wantRoute, wantSess)
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:9999/corr/"+url.PathEscape(token)+"/v1/messages", nil)
	gotLID, gotProd, gotStep, gotRoute, gotSess, gotPath := extractAnthropicPathCorrelation(req)
	if gotLID != wantLID || gotProd != wantProd || gotStep != wantStep || gotRoute != wantRoute || gotSess != wantSess || gotPath != "/v1/messages" {
		t.Fatalf("round-trip mismatch: got (%q, %q, %d, %q, %q, %q)", gotLID, gotProd, gotStep, gotRoute, gotSess, gotPath)
	}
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
	if h.Sessions.Manager.Coordinator.Model.LLMService.UtilityCallsEnabled() {
		t.Fatal("fail-closed: host must be booted with wiring.WithUtilityCallsPolicy(llm.UtilityCallsDisabled)")
	}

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
	sharedClient := providerhttp.RequestClient()
	t.Cleanup(sharedClient.CloseIdleConnections)
	baseProv := anthropic.New(routeID, loopbackURL, "fixture-anthropic-key", []modelinfo.Entry{{ID: modelID, ContextLength: winSpec.WindowTokens}}).
		WithPromptCache(claudePolicy).
		WithHTTPClient(sharedClient)
	var seq atomic.Int64
	wrapped := &pc03AnthropicCorrelatingProvider{
		Provider:    baseProv,
		client:      sharedClient,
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
	write1h := res.Bins.WriteByTTL[time.Hour]
	write5m := res.Bins.WriteByTTL[5*time.Minute]
	usage := map[string]any{
		"input_tokens":                res.Bins.Uncached,
		"cache_creation_input_tokens": res.Bins.TotalWrites(),
		"cache_creation": map[string]any{
			"ephemeral_1h_input_tokens": write1h,
			"ephemeral_5m_input_tokens": write5m,
		},
		"cache_read_input_tokens": res.Bins.Read,
		"output_tokens":           24,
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
	if err := json.NewDecoder(strings.NewReader(pairedText[start:])).Decode(&payload); err != nil {
		return "", 0, fmt.Errorf("decode paired anthropic recall history payload: %w", err)
	}
	if payload.History == nil {
		return "", 0, fmt.Errorf("decode paired anthropic recall history payload: missing history")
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
	type spec struct{ jobID, filePath, anchor, briefGoal string }
	candidates := []spec{
		{"worker_a", "worker_a.go", "WorkerAnchorA", "Inspect worker_a.go and report WorkerAnchorA."},
		{"worker_b", "worker_b.go", "WorkerAnchorB", "Inspect worker_b.go and report WorkerAnchorB."},
		{"worker_c", "worker_c.go", "WorkerAnchorC", "Inspect worker_c.go and report WorkerAnchorC."},
	}
	var matched []spec
	for _, c := range candidates {
		if strings.Contains(userText, c.briefGoal) {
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

func logHost48TokenBounds(t *testing.T, cellID string, attempts []ObservedWireAttempt) {
	t.Helper()
	var firstCoord, maxCoord, firstWorker, maxWorker int
	for _, a := range attempts {
		switch a.ProducerKind {
		case modelcall.ProducerCoordinator:
			if firstCoord == 0 {
				firstCoord = a.InputTokens
			}
			if a.InputTokens > maxCoord {
				maxCoord = a.InputTokens
			}
		case modelcall.ProducerWorker:
			if firstWorker == 0 {
				firstWorker = a.InputTokens
			}
			if a.InputTokens > maxWorker {
				maxWorker = a.InputTokens
			}
		default:
			// Helper/utility producers do not contribute to coordinator/worker bounds.
		}
	}
	t.Logf("%s token bounds: first_coord=%d max_coord=%d first_worker=%d max_worker=%d", cellID, firstCoord, maxCoord, firstWorker, maxWorker)
}

func countCompletedCommandToolResults(msgs []api.Message) int {
	n := 0
	for _, m := range msgs {
		if m.Role == api.MessageRoleTool && m.ToolResult != nil &&
			m.ToolResult.Tool == "command" &&
			m.ToolResult.Outcome == api.ToolResultOutcomeCompleted {
			n++
		}
	}
	return n
}

// verifyCompletedCommandSequence verifies that durable completed `command`
// tool results in SQLite match the exact expected ordered command strings with
// no duplicates or missing steps.
func verifyCompletedCommandSequence(t *testing.T, label string, msgs []api.Message, expectedCmds []string) int {
	t.Helper()
	var gotCmds []string
	for _, m := range msgs {
		if m.Role == api.MessageRoleTool && m.ToolResult != nil &&
			m.ToolResult.Tool == "command" &&
			m.ToolResult.Outcome == api.ToolResultOutcomeCompleted {
			cmd, _ := m.ToolResult.ToolArgs["command"].(string)
			gotCmds = append(gotCmds, strings.TrimSpace(cmd))
		}
	}
	if len(gotCmds) != len(expectedCmds) {
		t.Fatalf("%s durable completed commands = %d, want exact %d", label, len(gotCmds), len(expectedCmds))
	}
	for i, wantCmd := range expectedCmds {
		if gotCmds[i] != wantCmd {
			t.Fatalf("%s command sequence mismatch at index %d: got %q, want %q", label, i, gotCmds[i], wantCmd)
		}
	}
	return len(gotCmds)
}

// verifyCompletedCommandReadSequence verifies that durable completed `command`
// tool results in SQLite match the exact expected ordered list of `cat <path>`
// reads with no duplicates or missing files.
func verifyCompletedCommandReadSequence(t *testing.T, label string, msgs []api.Message, expectedPaths []string) int {
	t.Helper()
	expectedCmds := make([]string, len(expectedPaths))
	for i, p := range expectedPaths {
		expectedCmds[i] = "cat " + p
	}
	return verifyCompletedCommandSequence(t, label, msgs, expectedCmds)
}

// verifyTwoStepRecallForRoute validates both recall steps against durable
// SQLite state (step-1 index record_request, step-2 record entry.content and
// source hint) and against the final coordinator wire request for both
// automatic_prefix (OpenAI-compat) and direct_claude (Anthropic) routes.
func verifyTwoStepRecallForRoute(
	t *testing.T,
	label, routeKind string,
	msgs []api.Message,
	finalTurnWire []byte,
	hiddenSentinel, sourceHint, step2Err string,
) HostWorkloadRecallEvidence {
	t.Helper()
	if routeKind == "automatic_prefix" {
		verifyTwoStepRecallRecovery(t, label, msgs, finalTurnWire, hiddenSentinel, sourceHint, step2Err)
		return HostWorkloadRecallEvidence{
			Step1IndexOK:           true,
			Step2RecordOK:          true,
			SentinelVerifiedOnWire: true,
			SourceVerified:         true,
		}
	}

	// Direct Claude runs the exact same durable SQLite step-1/step-2 checks,
	// plus Anthropic tool_use/tool_result wire pairing on finalTurnWire.
	if step2Err != "" {
		t.Fatalf("%s direct_claude step-2 recall extraction failed: %s", label, step2Err)
	}
	var recallCalls []api.ToolCall
	for _, m := range msgs {
		if m.Role != api.MessageRoleAssistant {
			continue
		}
		for _, tc := range m.ToolCalls {
			if tc.Name == "recall" {
				recallCalls = append(recallCalls, tc)
			}
		}
	}
	if len(recallCalls) < 2 {
		t.Fatalf("%s direct_claude missing step-2 recall call: got %d recall calls", label, len(recallCalls))
	}
	step1Call := recallCalls[len(recallCalls)-2]
	step2Call := recallCalls[len(recallCalls)-1]
	var step1Body string
	for _, m := range msgs {
		if m.Role == api.MessageRoleTool && m.ToolResult != nil && m.ToolResult.ToolCallID == step1Call.ID {
			step1Body = m.Content + "\n" + m.ToolResult.Content
			break
		}
	}
	wantMsgID, wantSeq := "", int64(0)
	if idxStart := strings.Index(step1Body, "{"); idxStart >= 0 {
		var idxPayload struct {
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
		if err := json.NewDecoder(strings.NewReader(step1Body[idxStart:])).Decode(&idxPayload); err == nil && idxPayload.History != nil {
			for _, e := range idxPayload.History.Entries {
				if e.Role == "tool" && e.Record != nil && e.Record.MessageID != "" && e.Record.SourceSeq > 0 {
					wantMsgID = e.Record.MessageID
					wantSeq = e.Record.SourceSeq
					break
				}
			}
		}
	}
	histArgs, _ := step2Call.Args["history"].(map[string]any)
	msgIDArg, _ := histArgs["message_id"].(string)
	searchArg, _ := histArgs["search"].(string)
	var seqArg int64
	switch v := histArgs["source_seq"].(type) {
	case float64:
		seqArg = int64(v)
	case int64:
		seqArg = v
	case int:
		seqArg = int64(v)
	}
	if strings.TrimSpace(msgIDArg) == "" || strings.TrimSpace(searchArg) != "" {
		t.Fatalf("%s direct_claude step-2 recall %q invalid args: %v", label, step2Call.ID, step2Call.Args)
	}
	if wantMsgID != "" && (msgIDArg != wantMsgID || seqArg != wantSeq) {
		t.Fatalf("%s direct_claude step-2 coordinates (%q, seq=%d) != step-1 (%q, seq=%d)",
			label, msgIDArg, seqArg, wantMsgID, wantSeq)
	}
	var step2Result *api.ToolResult
	var step2Body string
	for _, m := range msgs {
		if m.Role == api.MessageRoleTool && m.ToolResult != nil && m.ToolResult.ToolCallID == step2Call.ID {
			step2Result = m.ToolResult
			step2Body = m.Content + "\n" + m.ToolResult.Content
			break
		}
	}
	if step2Result == nil || step2Result.Outcome != api.ToolResultOutcomeCompleted {
		t.Fatalf("%s direct_claude step-2 recall %q did not complete durably", label, step2Call.ID)
	}
	var entryContent string
	if recStart := strings.Index(step2Body, "{"); recStart >= 0 {
		var recPayload struct {
			History *struct {
				Entries []struct {
					Content string `json:"content"`
				} `json:"entries"`
			} `json:"history"`
		}
		if err := json.NewDecoder(strings.NewReader(step2Body[recStart:])).Decode(&recPayload); err == nil &&
			recPayload.History != nil && len(recPayload.History.Entries) > 0 {
			entryContent = recPayload.History.Entries[0].Content
		}
	}
	sawSentinel := strings.Contains(entryContent, hiddenSentinel)
	sawSource := strings.Contains(entryContent, sourceHint)
	if !sawSentinel || !sawSource {
		t.Fatalf("%s direct_claude step-2 entry.content check failed: sawSentinel=%v sawSource=%v", label, sawSentinel, sawSource)
	}
	wireTxt, wireOK := extractAnthropicPairedToolResultContent(finalTurnWire, "recall")
	if !wireOK || !strings.Contains(wireTxt, hiddenSentinel) {
		t.Fatalf("%s direct_claude final wire missing paired step-2 recall sentinel %q", label, hiddenSentinel)
	}
	return HostWorkloadRecallEvidence{
		Step1IndexOK:           true,
		Step2RecordOK:          true,
		SentinelVerifiedOnWire: true,
		SourceVerified:         true,
	}
}

func expectedDirectClaudeHostOutcome() HostWorkloadCellOutcome {
	if prePC07BranchExpectsDirectClaudeRefusal {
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
	pairedRec := newCandidatePairedRecorder(t, cellID, workload, winSpec, routeKind, routeID, modelID)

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
		// Full PC03 card scripts: 300 calls (Agent+Build with real mutating
		// workspace write + progress closure) for implementation_long across
		// all 6 windows (including 32K, using production deferred-tool surface
		// via WithDecider), and 40 calls (Ask) for review_short.
		isImpl := workload == "implementation_long"
		totalCalls := 40
		maxWait := 90 * time.Second
		ctxTimeout := 120 * time.Second
		if isImpl {
			totalCalls = 300
			maxWait = 7 * time.Minute
			ctxTimeout = 8 * time.Minute
		}
		readTurns := totalCalls - 3 // reads (+ mutating write & progress close on impl) + 2-step recall + final answer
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
			lid, prod, stepIdx, gotRouteID, sessIDCorr, ep := extractAnthropicPathCorrelation(r)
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
			pairedRec.Record(r, raw, lid, prod, stepIdx, gotRouteID, sessIDCorr, ep, http.StatusOK, res)
			clk.Advance(1 * time.Second)

			switch {
			case prod != modelcall.ProducerCoordinator:
				writeResp(w, raw, fmt.Sprintf("msg_h48_u_%d", stepIdx), res, nil, "H48 session")
			case n <= readTurns:
				if isImpl && n == readTurns-1 {
					writeResp(w, raw, fmt.Sprintf("msg_h48_%d", stepIdx), res, []openAIToolCallSpec{{
						ID:   fmt.Sprintf("call_h48_write_%03d", n),
						Name: "command",
						Args: map[string]any{"command": fmt.Sprintf("printf 'package h48pkg\\n// applied %s\\n' > pkg/impl_applied.go", winSpec.ID)},
					}}, "")
				} else if isImpl && n == readTurns {
					writeResp(w, raw, fmt.Sprintf("msg_h48_%d", stepIdx), res, []openAIToolCallSpec{{
						ID:   fmt.Sprintf("call_h48_progress_%03d", n),
						Name: "update_progress",
						Args: map[string]any{"update": []any{map[string]any{"id": "p1", "state": "done"}}},
					}}, "")
				} else {
					writeResp(w, raw, fmt.Sprintf("msg_h48_%d", stepIdx), res, []openAIToolCallSpec{{
						ID:   fmt.Sprintf("call_h48_%03d", n),
						Name: "command",
						Args: map[string]any{"command": fmt.Sprintf("cat pkg/mod%03d.go", n)},
					}}, "")
				}
			case n == readTurns+1:
				writeResp(w, raw, fmt.Sprintf("msg_h48_%d", stepIdx), res, []openAIToolCallSpec{{
					ID:   fmt.Sprintf("call_h48_rec_idx_%03d", n),
					Name: "recall",
					Args: map[string]any{
						"history": map[string]any{
							"through_ord": 900,
							"search":      anchorPrefix + "001",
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
					ID:   fmt.Sprintf("call_h48_rec_body_%03d", n),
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
				writeResp(w, raw, fmt.Sprintf("msg_h48_%d", stepIdx), res, nil, fmt.Sprintf("H48 %s/%s complete.", workload, winSpec.ID))
			}
		}))
		t.Cleanup(srv.Close)

		storeDir := t.TempDir()
		wiring.CleanupBundledRuntime(t, filepath.Join(storeDir, "config"))
		h := wiring.BuildForTestAt(t, storeDir,
			wiring.WithUtilityCallsPolicy(llm.UtilityCallsDisabled),
			wiring.WithDecider(&decidetest.Fake{}),
		)
		client := registerHost48Route(t, h, routeKind, srv.URL, routeID, modelID, "h48-"+cellID, winSpec, totalCalls+10)
		pairedRec.BeginBoot1()

		workspaceDir := t.TempDir()
		testutil.FailErr(t, "write root AGENTS.md", os.WriteFile(filepath.Join(workspaceDir, "AGENTS.md"), []byte(strings.Repeat("Review policy rule. ", 200)), 0o600))
		testutil.FailErr(t, "mkdir docs", os.MkdirAll(filepath.Join(workspaceDir, "docs"), 0o700))
		testutil.FailErr(t, "write docs/AGENTS.md", os.WriteFile(filepath.Join(workspaceDir, "docs", "AGENTS.md"), []byte("Nested docs policy.\n"), 0o600))
		testutil.FailErr(t, "mkdir pkg", os.MkdirAll(filepath.Join(workspaceDir, "pkg"), 0o700))
		filler := ""
		if workload == "implementation_long" {
			if winSpec.ID == "1m_explicit" {
				// ~3.2 KB/file × 297 reads ≈ 950 KB (~237k tokens) exceeds auto cap 196,608.
				filler = strings.Repeat("// sustained explicit-1M implementation verification evidence line\n", 48)
			} else {
				// ~750 bytes/file × 297 reads ≈ 223 KB (~55k tokens) triggers 32K reduction.
				filler = strings.Repeat("// implementation module verification evidence line\n", 14)
			}
		}
		for i := 1; i <= readTurns; i++ {
			hiddenLine := ""
			if i == 1 {
				hiddenLine = fmt.Sprintf("const hiddenH48 = %q\n", hiddenSentinel)
			}
			body := fmt.Sprintf("package h48pkg\n\n// source: pkg/mod%03d.go\nfunc %s%03d() string { return \"v-%03d\" }\n%s%s", i, anchorPrefix, i, i, hiddenLine, filler)
			testutil.FailErr(t, fmt.Sprintf("write pkg/mod%03d.go", i), os.WriteFile(filepath.Join(workspaceDir, "pkg", fmt.Sprintf("mod%03d.go", i)), []byte(body), 0o600))
		}

		var createReq api.CreateSessionRequest
		if isImpl {
			wiring.WriteTestProjectApprovalsAllowWrite(t, workspaceDir)
			agentMode := api.SessionModeAgent
			createReq = api.CreateSessionRequest{
				Mode:       &agentMode,
				Posture:    api.SessionPostureBuild,
				ProviderID: client.providerID,
				Model:      client.modelID,
			}
		} else {
			askMode := api.SessionModeAsk
			createReq = api.CreateSessionRequest{
				Mode:       &askMode,
				ProviderID: client.providerID,
				Model:      client.modelID,
			}
		}
		sess, err := h.CreateHarnessSession(t, createReq, workspaceDir)
		testutil.FailErr(t, "create session", err)

		ctx, cancel := context.WithTimeout(h.OwnerCtx(t, context.Background()), ctxTimeout)
		defer cancel()
		if isImpl {
			// Seed pending progress so CheckReachedMutationProgress admits the
			// real workspace write at turn readTurns-1; turn readTurns closes
			// row p1 ("done") so OpenProgress does not emit PROGRESS_OPEN_BEFORE_CLOSEOUT.
			h.SeedProgress(t, ctx, sess.ID)
		}
		verifySessionAndPlannerBinding(t, ctx, h, sess.ID, client, winSpec.WindowSource)

		progressFn := func() int {
			mu.Lock()
			defer mu.Unlock()
			return coordCalls
		}
		promptText := host48FirstPrompt(workload)
		runCtx, runCancel := context.WithCancel(ctx)
		defer runCancel()
		_, submitErr := h.Sessions.Manager.Submissions.Prompt(runCtx, sess.ID, promptText)
		if checkPrePC07Refusal(submitErr) {
			return inv
		}
		testutil.FailErr(t, "submit prompt", submitErr)

		msgs := waitForAssistantTextWithProgress(t, ctx, h, sess.ID, fmt.Sprintf("H48 %s/%s complete", workload, winSpec.ID), maxWait, 30*time.Second, progressFn)
		pairedRec.EndBoot1()

		mu.Lock()
		observed := append([]ObservedWireAttempt(nil), attempts...)
		reads := totalCacheReads
		wireFinal := append([]byte(nil), finalTurnWire...)
		gotStep2Err := step2Err
		mu.Unlock()

		recallEv := verifyTwoStepRecallForRoute(t, cellID, routeKind, msgs, wireFinal, hiddenSentinel, "mod001.go", gotStep2Err)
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
		expectedCmds := make([]string, 0, readTurns)
		for i := 1; i <= readTurns; i++ {
			if isImpl && i == readTurns-1 {
				expectedCmds = append(expectedCmds, fmt.Sprintf("printf 'package h48pkg\\n// applied %s\\n' > pkg/impl_applied.go", winSpec.ID))
			} else if isImpl && i == readTurns {
				// Turn readTurns calls update_progress to close p1, not command.
				continue
			} else {
				expectedCmds = append(expectedCmds, fmt.Sprintf("cat pkg/mod%03d.go", i))
			}
		}
		observedCmds := verifyCompletedCommandSequence(t, cellID, msgs, expectedCmds)
		if isImpl {
			appliedRaw, rErr := os.ReadFile(filepath.Join(workspaceDir, "pkg", "impl_applied.go"))
			testutil.FailErr(t, cellID+" read mutated pkg/impl_applied.go", rErr)
			if !strings.Contains(string(appliedRaw), "// applied "+winSpec.ID) {
				t.Fatalf("%s mutated pkg/impl_applied.go missing marker: %q", cellID, string(appliedRaw))
			}
		}
		logHost48TokenBounds(t, cellID, observed)
		inv.Outcome = HostCellOutcomePassedPositive
		inv.ActualHostCompletions = countCompletionsByRole(observed)
		inv.ReachedWork.FilesRead = observedCmds
		inv.RecallEvidence = recallEv
		pairedRec.Export(t, inv, PairedCompletionEvidence{
			FilesRead:            observedCmds,
			WriteVerified:        isImpl,
			RecallStep1IndexOK:   recallEv.Step1IndexOK,
			RecallStep2RecordOK:  recallEv.Step2RecordOK,
			RecallSentinelOnWire: recallEv.SentinelVerifiedOnWire,
			RecallSourceVerified: recallEv.SourceVerified,
		})
		return inv

	case "worker_fanout":
		// 5 coordinator sends in genuine Agent+Build (production deferred-tool
		// implement_investigate surface via WithDecider):
		// (1) request_tools("task") to load task, (2) fan out 3 parallel
		// repo-researcher workers, (3) wait(all_workers_idle) on implement_park
		// to park before workers finish, (4) legitimate post-worker wake calling
		// update_progress(p1=done, acknowledge_results=[...]) for all 3 durable
		// worker results, (5) final completion closeout.
		const expectedCoordSends = 5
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
			pairedRec.Record(r, raw, lid, prod, stepIdx, gotRouteID, workerSessionID, ep, http.StatusOK, res)
			clk.Advance(1 * time.Second)

			switch prod {
			case modelcall.ProducerCoordinator:
				switch n {
				case 1:
					writeResp(w, raw, fmt.Sprintf("msg_wf_%d", stepIdx), res, []openAIToolCallSpec{
						{ID: "call_wf_load_task", Name: "request_tools", Args: map[string]any{"need": "task"}},
					}, "")
				case 2:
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
				case 3:
					writeResp(w, raw, fmt.Sprintf("msg_wf_%d", stepIdx), res, []openAIToolCallSpec{
						{
							ID:   "call_wf_wait_workers",
							Name: "wait",
							Args: map[string]any{
								"conditions": []any{map[string]any{"kind": "all_workers_idle"}},
							},
						},
					}, "")
				case 4:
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
					writeResp(w, raw, fmt.Sprintf("msg_wf_%d", stepIdx), res, []openAIToolCallSpec{
						{ID: "call_wf_progress_done", Name: "update_progress", Args: args},
					}, "")
				default:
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
			parkedOnce.Do(func() { close(parkedOnWait) })
			releaseOnce.Do(func() { close(releaseHandlers) })
			workloadCancel()
		})

		storeDir := t.TempDir()
		wiring.CleanupBundledRuntime(t, filepath.Join(storeDir, "config"))
		h := wiring.BuildForTestAt(t, storeDir,
			wiring.WithUtilityCallsPolicy(llm.UtilityCallsDisabled),
			wiring.WithDecider(&decidetest.Fake{}),
		)
		client := registerHost48Route(t, h, routeKind, srv.URL, routeID, modelID, "h48-"+cellID, winSpec, 30)
		h.Start(t)
		pairedRec.BeginBoot1()

		workspaceDir := t.TempDir()
		testutil.FailErr(t, "write worker_a.go", os.WriteFile(filepath.Join(workspaceDir, "worker_a.go"), []byte("package wf\n\nfunc WorkerAnchorA() string { return \"HIDDEN_WORKER_A_9101\" }\n"), 0o600))
		testutil.FailErr(t, "write worker_b.go", os.WriteFile(filepath.Join(workspaceDir, "worker_b.go"), []byte("package wf\n\nfunc WorkerAnchorB() string { return \"HIDDEN_WORKER_B_9202\" }\n"), 0o600))
		testutil.FailErr(t, "write worker_c.go", os.WriteFile(filepath.Join(workspaceDir, "worker_c.go"), []byte("package wf\n\nfunc WorkerAnchorC() string { return \"HIDDEN_WORKER_C_9303\" }\n"), 0o600))

		// Genuine Agent+Build across all 6 windows: WithDecider keeps
		// implement_investigate at its 11 floor tools (~15,915 tokens, fitting
		// legally inside 32K with 4,096 reserve), request_tools("task") loads
		// `task`, and turn 3 closes the seeded progress row p1 cleanly.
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
		verifySessionAndPlannerBinding(t, ctx, h, sess.ID, client, winSpec.WindowSource)
		_, submitErr := h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, host48FirstPrompt(workload))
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
		testutil.WaitFor(t, cellID+" coordinator parked on wait", func() bool {
			if err := ctx.Err(); err != nil {
				t.Fatalf("%s coordinator parked on wait: context terminated (%v) [%s]", cellID, err, wfDiag("park"))
			}
			if loop.Admission.PromptExecutionActive(sess.ID) || loop.Turns.Active(sess.ID) {
				return false
			}
			if !loop.Waits.IsSleeping(sess.ID) || !slices.Contains(loop.Waits.Triggers(sess.ID), loopwake.WaitTriggerAllWorkersIdle) {
				return false
			}
			var armedLeases int
			if qErr := h.DB.QueryRowContext(ctx, "SELECT count(*) FROM wait_leases WHERE session_id = ? AND status = 'armed'", sess.ID).Scan(&armedLeases); qErr != nil {
				t.Fatalf("%s coordinator parked on wait: query armed wait_leases failed (%v) [%s]", cellID, qErr, wfDiag("park"))
			}
			if armedLeases != 1 {
				return false
			}
			gotSess, sErr := h.Store.Sessions.Get(ctx, sess.ID)
			if sErr != nil {
				t.Fatalf("%s coordinator parked on wait: read session failed (%v) [%s]", cellID, sErr, wfDiag("park"))
			}
			if gotSess == nil || gotSess.Status != api.SessionStatusBusy {
				return false
			}
			tMsgs, mErr := h.Store.Transcript.GetMessages(ctx, sess.ID)
			if mErr != nil {
				t.Fatalf("%s coordinator parked on wait: read transcript failed (%v) [%s]", cellID, mErr, wfDiag("park"))
			}
			for _, m := range tMsgs {
				if m.ToolResult != nil && m.ToolResult.Tool == "wait" && m.ToolResult.Outcome == api.ToolResultOutcomeCompleted {
					return true
				}
			}
			return false
		})
		var completedBeforeRelease int
		testutil.FailErr(t, cellID+" query completed worker jobs before release",
			h.DB.QueryRowContext(ctx, "SELECT count(*) FROM worker_jobs WHERE parent_session_id = ? AND status = 'complete'", sess.ID).Scan(&completedBeforeRelease))
		if completedBeforeRelease != 0 {
			t.Fatalf("%s expected 0 completed worker jobs before releasing wait park barrier, got %d", cellID, completedBeforeRelease)
		}
		mu.Lock()
		coordBeforeRelease := coordCalls
		mu.Unlock()
		if coordBeforeRelease != 3 {
			t.Fatalf("%s expected exactly 3 coordinator sends before releasing wait park barrier, got %d", cellID, coordBeforeRelease)
		}
		parkedOnce.Do(func() { close(parkedOnWait) })

		drainWG.Wait()
		for i, dErr := range drainErrs {
			testutil.FailErr(t, fmt.Sprintf("DrainPendingWorkerJobs[%d]", i), dErr)
		}
		waitForAssistantText(t, ctx, h, sess.ID, "H48 worker fanout complete", 30*time.Second)
		// After a host wake turn settles cleanly, OnTurnComplete parks in
		// awaiting-user sleep (SleepMoverUser, wait_lifecycle.go:161-173) and sets
		// SessionStatusIdle. Verify the full idle-gate quiescence contract
		// (session_quiescence.go) plus zero worker-wait trigger and zero unaccounted results.
		testutil.WaitFor(t, cellID+" coordinator quiescent after wake closeout", func() bool {
			if err := ctx.Err(); err != nil {
				t.Fatalf("%s coordinator quiescent after wake closeout: context terminated (%v) [%s]", cellID, err, wfDiag("quiesce"))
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
				t.Fatalf("%s coordinator quiescent after wake closeout: query wait_leases failed (%v) [%s]", cellID, qErr, wfDiag("quiesce"))
			}
			if outstandingLeases != 0 {
				return false
			}
			if len(h.Sessions.Manager.Coordinator.ProgressClosure.UnaccountedResults(sess.ID)) != 0 {
				return false
			}
			gotSess, sErr := h.Store.Sessions.Get(ctx, sess.ID)
			if sErr != nil {
				t.Fatalf("%s coordinator quiescent after wake closeout: read session failed (%v) [%s]", cellID, sErr, wfDiag("quiesce"))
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
		pairedRec.EndBoot1()

		mu.Lock()
		observed := append([]ObservedWireAttempt(nil), captured...)
		reads := totalCacheReads
		peak := peakDistinctWorkers
		gotAckHandles := ackHandlesCount
		gotMissingWire := append([]string(nil), missingWireAckHandles...)
		gotSends := make(map[string]int, len(jobSends))
		for k, v := range jobSends {
			gotSends[k] = v
		}
		gotPayloads := make(map[string]string, len(jobPayloads))
		for k, v := range jobPayloads {
			gotPayloads[k] = v
		}
		mu.Unlock()

		if len(gotMissingWire) > 0 {
			t.Fatalf("%s call 4 provider wire input missing worker acknowledgement handle(s): %v", cellID, gotMissingWire)
		}
		if gotAckHandles != 3 {
			t.Fatalf("%s expected update_progress on wake turn to acknowledge 3 distinct wire-visible worker results, got %d", cellID, gotAckHandles)
		}
		if tMsgs, mErr := h.Store.Transcript.GetMessages(ctx, sess.ID); mErr == nil {
			for _, m := range tMsgs {
				if m.ToolResult != nil && m.ToolResult.Outcome == api.ToolResultOutcomeRejected {
					t.Fatalf("%s unexpected rejected tool result %q during worker_fanout", cellID, m.ToolResult.Tool)
				}
				if m.Kind == api.MessageKindCloseoutBlocked {
					t.Fatalf("%s unexpected closeout_blocked message during worker_fanout (signal=%q)", cellID, m.HostSignalID)
				}
				if m.Kind == api.MessageKindCoordinatorGuidance {
					if _, _, repair := api.ParseHostSignal(m.HostSignalID); repair != nil {
						t.Fatalf("%s unexpected coordinator guidance rejection during worker_fanout (code=%q signal=%q)", cellID, repair.Code, m.HostSignalID)
					}
				}
			}
		} else {
			testutil.FailErr(t, cellID+" read transcript for rejection check", mErr)
		}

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
		// Derive FilesRead from durable worker child session transcripts.
		durableWorkerReads := 0
		if jobs, jErr := h.Workers.Queue.ListBySession(ctx, sess.ProjectID, sess.ID, api.WorkerStatusComplete); jErr == nil {
			for _, job := range jobs {
				if job.ChildSessionID == "" {
					continue
				}
				if wMsgs, wErr := h.Store.Transcript.GetMessages(ctx, job.ChildSessionID); wErr == nil {
					durableWorkerReads += countCompletedCommandToolResults(wMsgs)
				}
			}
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
		logHost48TokenBounds(t, cellID, observed)
		inv.Outcome = HostCellOutcomePassedPositive
		inv.ActualHostCompletions = countCompletionsByRole(observed)
		inv.ReachedWork.FilesRead = durableWorkerReads
		inv.ReachedWork.WorkerJobsCompleted = completedJobs
		pairedRec.Export(t, inv, PairedCompletionEvidence{
			FilesRead:              durableWorkerReads,
			WorkerJobsCompleted:    completedJobs,
			PeakWorkerOverlap:      peak,
			WorkerPayloadsVerified: true,
		})
		return inv

	case "restart_mid_session":
		// Full PC03 card script: 300 total calls with real store restart at call 150.
		const restartCall = 150
		const totalCalls = 300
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
			lid, prod, stepIdx, gotRouteID, sessIDCorr, ep := extractAnthropicPathCorrelation(r)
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
				if coordCalls == restartCall+1 {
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
			pairedRec.Record(r, raw, lid, prod, stepIdx, gotRouteID, sessIDCorr, ep, http.StatusOK, res)
			clk.Advance(1 * time.Second)

			switch {
			case prod != modelcall.ProducerCoordinator:
				writeResp(w, raw, fmt.Sprintf("msg_rb_u_%d", stepIdx), res, nil, "H48 restart session")
			case n < restartCall:
				writeResp(w, raw, fmt.Sprintf("msg_rb_%03d", stepIdx), res, []openAIToolCallSpec{{
					ID:   fmt.Sprintf("call_rb_%03d", n),
					Name: "command",
					Args: map[string]any{"command": fmt.Sprintf("cat pkg/mod%03d.go", n)},
				}}, "")
			case n == restartCall:
				ckptReply, _ := host48RestartBoot2CheckpointAndPrompt()
				writeResp(w, raw, fmt.Sprintf("msg_rb_%03d", stepIdx), res, nil, ckptReply)
			case n < totalCalls-2:
				writeResp(w, raw, fmt.Sprintf("msg_rb_%03d", stepIdx), res, []openAIToolCallSpec{{
					ID:   fmt.Sprintf("call_rb_%03d", n),
					Name: "command",
					Args: map[string]any{"command": fmt.Sprintf("cat pkg/mod%03d.go", n)},
				}}, "")
			case n == totalCalls-2:
				writeResp(w, raw, fmt.Sprintf("msg_rb_%03d", stepIdx), res, []openAIToolCallSpec{{
					ID:   fmt.Sprintf("call_rb_rec_idx_%03d", n),
					Name: "recall",
					Args: map[string]any{
						"history": map[string]any{
							"through_ord": 900,
							"search":      "H48RestartAnchor001",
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
				writeResp(w, raw, fmt.Sprintf("msg_rb_%03d", stepIdx), res, []openAIToolCallSpec{{
					ID:   fmt.Sprintf("call_rb_rec_body_%03d", n),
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
				writeResp(w, raw, fmt.Sprintf("msg_rb_%03d", stepIdx), res, nil, "H48 post-restart 300-call session complete.")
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
				hiddenLine = fmt.Sprintf("const hiddenH48Restart = %q\n", hiddenSentinel)
			}
			body := fmt.Sprintf("package h48rb\n\n// source: pkg/mod%03d.go\nfunc H48RestartAnchor%03d() string { return \"rb-%03d\" }\n%s", i, i, i, hiddenLine)
			testutil.FailErr(t, fmt.Sprintf("write pkg/mod%03d.go", i), os.WriteFile(filepath.Join(workspaceDir, "pkg", fmt.Sprintf("mod%03d.go", i)), []byte(body), 0o600))
		}

		var sessID string
		bootsCompleted := 0
		prePC07Done := false
		progressFn := func() int {
			mu.Lock()
			defer mu.Unlock()
			return coordCalls
		}
		t.Run("boot1", func(t *testing.T) {
			h1 := wiring.BuildForTestAt(t, storeDir,
				wiring.WithUtilityCallsPolicy(llm.UtilityCallsDisabled),
				wiring.WithDecider(&decidetest.Fake{}),
			)
			c1 := registerHost48Route(t, h1, routeKind, srv.URL, routeID, modelID, "h48-"+cellID+"-b1", winSpec, totalCalls+10)
			pairedRec.BeginBoot1()
			defer pairedRec.EndBoot1()
			askMode := api.SessionModeAsk
			sess, err := h1.CreateHarnessSession(t, api.CreateSessionRequest{Mode: &askMode, ProviderID: c1.providerID, Model: c1.modelID}, workspaceDir)
			testutil.FailErr(t, "create session", err)
			sessID = sess.ID
			ctx, cancel := context.WithTimeout(h1.OwnerCtx(t, context.Background()), 4*time.Minute)
			defer cancel()
			verifySessionAndPlannerBinding(t, ctx, h1, sessID, c1, winSpec.WindowSource)
			_, submitErr := h1.Sessions.Manager.Submissions.Prompt(ctx, sessID, host48FirstPrompt(workload))
			if checkPrePC07Refusal(submitErr) {
				prePC07Done = true
				return
			}
			testutil.FailErr(t, "submit boot1 prompt", submitErr)
			waitForAssistantTextWithProgress(t, ctx, h1, sessID, "H48 boot1 checkpoint at call 150 persisted", 3*time.Minute, 30*time.Second, progressFn)
			bootsCompleted++
		})
		if prePC07Done {
			return inv
		}
		if bootsCompleted != 1 || sessID == "" {
			t.Fatalf("%s: aborting boot2 because boot1 failed", cellID)
		}

		h2 := wiring.BuildForTestAt(t, storeDir,
			wiring.WithUtilityCallsPolicy(llm.UtilityCallsDisabled),
			wiring.WithDecider(&decidetest.Fake{}),
		)
		c2 := registerHost48Route(t, h2, routeKind, srv.URL, routeID, modelID, "h48-"+cellID+"-b2", winSpec, totalCalls+10)
		pairedRec.BeginBoot2()
		ctx, cancel := context.WithTimeout(h2.OwnerCtx(t, context.Background()), 4*time.Minute)
		defer cancel()
		verifySessionAndPlannerBinding(t, ctx, h2, sessID, c2, winSpec.WindowSource)
		_, boot2Prompt := host48RestartBoot2CheckpointAndPrompt()
		submitPromptWithProgressWatchdog(t, ctx, h2, sessID,
			boot2Prompt,
			30*time.Second, progressFn)
		msgs := waitForAssistantTextWithProgress(t, ctx, h2, sessID, "H48 post-restart 300-call session complete", 3*time.Minute, 30*time.Second, progressFn)
		pairedRec.EndBoot2()
		bootsCompleted++

		mu.Lock()
		observed := append([]ObservedWireAttempt(nil), attempts...)
		firstRead := firstPostRestartRead
		wireFinal := append([]byte(nil), finalTurnWire...)
		gotStep2Err := step2Err
		mu.Unlock()

		if firstRead == 0 {
			t.Fatalf("%s expected warm prompt-cache hit on Boot 2 first coordinator dispatch (call 151)", cellID)
		}
		recallEv := verifyTwoStepRecallForRoute(t, cellID, routeKind, msgs, wireFinal, hiddenSentinel, "mod001.go", gotStep2Err)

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
		// Boot 1 reads mod001..mod149 (149) + Boot 2 reads mod151..mod297 (147) = 296.
		expectedPaths := make([]string, 0, 296)
		for i := 1; i < restartCall; i++ {
			expectedPaths = append(expectedPaths, fmt.Sprintf("pkg/mod%03d.go", i))
		}
		for i := restartCall + 1; i < totalCalls-2; i++ {
			expectedPaths = append(expectedPaths, fmt.Sprintf("pkg/mod%03d.go", i))
		}
		observedReads := verifyCompletedCommandReadSequence(t, cellID, msgs, expectedPaths)
		inv.Outcome = HostCellOutcomePassedPositive
		inv.ActualHostCompletions = countCompletionsByRole(observed)
		inv.ReachedWork.FilesRead = observedReads
		inv.ReachedWork.RestartBootsComplete = bootsCompleted
		inv.RecallEvidence = recallEv
		pairedRec.Export(t, inv, PairedCompletionEvidence{
			FilesRead:             observedReads,
			RestartBootsCompleted: bootsCompleted,
			RecallStep1IndexOK:    recallEv.Step1IndexOK,
			RecallStep2RecordOK:   recallEv.Step2RecordOK,
			RecallSentinelOnWire:  recallEv.SentinelVerifiedOnWire,
			RecallSourceVerified:  recallEv.SourceVerified,
		})
		return inv
	}

	t.Fatalf("unsupported workload %q", workload)
	return inv
}

// TestPC03Host48CellWorkloadMatrix executes all 48 host-driven workload cells
// (4 full PC03 card workloads × 6 window/mode cells × 2 routes) through real
// wiring.BuildForTestAt, production routing, SQLite persistence, and strict
// promptcachesim verification, emitting a structured Host48CellInventorySummary
// that supports both full runs and sharded -run qualification merges.
func TestPC03Host48CellWorkloadMatrix(t *testing.T) {
	cfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "LoadConfigBudgetSnapshot", err)
	wantDirectClaude := expectedDirectClaudeHostOutcome()

	var mu sync.Mutex
	inventories := make([]HostWorkloadCellInventory, 0, 48)

	for _, workload := range host48Workloads {
		t.Run(workload, func(t *testing.T) {
			for _, winSpec := range host48WindowSpecs {
				t.Run(winSpec.ID, func(t *testing.T) {
					for _, routeKind := range host48Routes {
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
