package wiring

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/briefing"
	"github.com/lycaon/lycaon/internal/briefingstore"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/session/limits"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tokenest"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type qualAnthropicTurn struct {
	Thinking  string
	Signature string
	ToolID    string
	ToolName  string
	ToolArgs  map[string]any
	Text      string
}

type qualAnthropicRequest struct {
	Model    string            `json:"model"`
	Stream   bool              `json:"stream"`
	Tools    []json.RawMessage `json:"tools"`
	Thinking *struct {
		Type    string `json:"type"`
		Display string `json:"display"`
	} `json:"thinking"`
	Messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
}

type qualAnthropicContentBlock struct {
	Type      string `json:"type"`
	Text      string `json:"text,omitempty"`
	Thinking  string `json:"thinking,omitempty"`
	Signature string `json:"signature,omitempty"`
	ID        string `json:"id,omitempty"`
	Name      string `json:"name,omitempty"`
}

type scriptedAnthropicServer struct {
	t      *testing.T
	server *httptest.Server

	mu       sync.Mutex
	turns    []qualAnthropicTurn
	next     int
	requests [][]byte
	parsed   []qualAnthropicRequest
}

func newScriptedAnthropicServer(t *testing.T, turns []qualAnthropicTurn) *scriptedAnthropicServer {
	t.Helper()
	s := &scriptedAnthropicServer{t: t, turns: turns}
	s.server = httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(s.server.Close)
	return s
}

func (s *scriptedAnthropicServer) URL() string { return s.server.URL }

func (s *scriptedAnthropicServer) RequestCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

func (s *scriptedAnthropicServer) Snapshot() ([][]byte, []qualAnthropicRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw := make([][]byte, len(s.requests))
	for i, b := range s.requests {
		raw[i] = append([]byte(nil), b...)
	}
	parsed := append([]qualAnthropicRequest(nil), s.parsed...)
	return raw, parsed
}

func (s *scriptedAnthropicServer) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models") {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"claude-opus-5-5","display_name":"Claude Opus 5.5"}]}`)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req qualAnthropicRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// Background host utility calls (such as session title generation) carry no
	// tools; answer them without consuming scripted coordinator turns.
	if len(req.Tools) == 0 {
		if !req.Stream {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"msg_util","type":"message","role":"assistant","content":[{"type":"text","text":"Qualification session"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":4}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		for _, frame := range []string{
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_util\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Qualification session\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		} {
			_, _ = io.WriteString(w, frame)
			if flusher != nil {
				flusher.Flush()
			}
		}
		return
	}
	s.mu.Lock()
	s.requests = append(s.requests, body)
	s.parsed = append(s.parsed, req)
	idx := s.next
	s.next++
	var turn qualAnthropicTurn
	if idx < len(s.turns) {
		turn = s.turns[idx]
	} else {
		turn = qualAnthropicTurn{Text: "fallback-done"}
	}
	s.mu.Unlock()

	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	emit := func(event, data string) {
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
		if flusher != nil {
			flusher.Flush()
		}
	}
	emit("message_start", fmt.Sprintf(`{"type":"message_start","message":{"id":"msg_%02d","type":"message","role":"assistant","content":[],"usage":{"input_tokens":120,"output_tokens":1}}}`, idx))

	blockIdx := 0
	if turn.Signature != "" || turn.Thinking != "" {
		emit("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"thinking","thinking":""}}`, blockIdx))
		if turn.Thinking != "" {
			mid := len(turn.Thinking) / 2
			// Split on a valid UTF-8 rune boundary.
			for mid > 0 && !utf8.RuneStart(turn.Thinking[mid]) {
				mid--
			}
			for _, chunk := range []string{turn.Thinking[:mid], turn.Thinking[mid:]} {
				if chunk == "" {
					continue
				}
				delta, _ := json.Marshal(map[string]any{"type": "thinking_delta", "thinking": chunk})
				emit("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":%s}`, blockIdx, delta))
			}
		}
		if turn.Signature != "" {
			sigDelta, _ := json.Marshal(map[string]any{"type": "signature_delta", "signature": turn.Signature})
			emit("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":%s}`, blockIdx, sigDelta))
		}
		emit("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, blockIdx))
		blockIdx++
	}

	stopReason := "end_turn"
	if turn.ToolName != "" {
		stopReason = "tool_use"
		argsJSON, _ := json.Marshal(turn.ToolArgs)
		startBlock, _ := json.Marshal(map[string]any{"type": "tool_use", "id": turn.ToolID, "name": turn.ToolName, "input": map[string]any{}})
		emit("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":%s}`, blockIdx, startBlock))
		delta, _ := json.Marshal(map[string]any{"type": "input_json_delta", "partial_json": string(argsJSON)})
		emit("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":%s}`, blockIdx, delta))
		emit("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, blockIdx))
		blockIdx++
	}
	if turn.Text != "" {
		emit("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"text","text":""}}`, blockIdx))
		delta, _ := json.Marshal(map[string]any{"type": "text_delta", "text": turn.Text})
		emit("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":%s}`, blockIdx, delta))
		emit("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, blockIdx))
	}
	emit("message_delta", fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":%q},"usage":{"output_tokens":24}}`, stopReason))
	emit("message_stop", `{"type":"message_stop"}`)
}

type qualSummarizerCall struct {
	System    string
	Input     string
	MaxOutput int
}

type controlledQualSummarizer struct {
	mu       sync.Mutex
	revision string
	calls    []qualSummarizerCall
	replyFn  func(callIndex int, input string) (string, error)
}

func (s *controlledQualSummarizer) SummaryRevision(context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.revision, nil
}

func (s *controlledQualSummarizer) Summarize(ctx context.Context, system, input string, maxOutput int) (string, error) {
	if !compaction.SummaryFormatRequested(ctx) {
		return "short-chunk-summary", nil
	}
	s.mu.Lock()
	idx := len(s.calls)
	s.calls = append(s.calls, qualSummarizerCall{System: system, Input: input, MaxOutput: maxOutput})
	fn := s.replyFn
	s.mu.Unlock()
	return fn(idx, input)
}

func (s *controlledQualSummarizer) Snapshot() []qualSummarizerCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]qualSummarizerCall(nil), s.calls...)
}

func writeAnthropicLocalCatalog(t *testing.T, storeDir, baseURL string) {
	t.Helper()
	configDir := filepath.Join(storeDir, "config")
	testutil.FailErr(t, "mkdir config dir", os.MkdirAll(configDir, 0o700))
	doc := fmt.Sprintf(`providers:
  - id: anthropic
    kind: anthropic
    base_url: %s/v1
    requires_api_key: false
    models:
      - id: claude-opus-5-5
        context_length: 200000
        max_tokens: 16384
`, baseURL)
	testutil.FailErr(t, "write providers.local.yaml", os.WriteFile(filepath.Join(configDir, "providers.local.yaml"), []byte(doc), 0o600))
}

func tailRunes(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[len(r)-maxRunes:])
}

func extractThinkingBlocksFromRequest(t *testing.T, req qualAnthropicRequest) []json.RawMessage {
	t.Helper()
	var blocks []json.RawMessage
	for _, msg := range req.Messages {
		if msg.Role != "assistant" {
			continue
		}
		var parts []json.RawMessage
		if err := json.Unmarshal(msg.Content, &parts); err != nil {
			continue
		}
		for _, raw := range parts {
			var blk qualAnthropicContentBlock
			if err := json.Unmarshal(raw, &blk); err != nil {
				continue
			}
			if blk.Type == "thinking" {
				blocks = append(blocks, raw)
			}
		}
	}
	return blocks
}

var (
	qualRecallQueryRE   = regexp.MustCompile("`recall\\(query=\"([^\"]+)\"\\)`")
	qualRecallHistoryRE = regexp.MustCompile("`recall\\(history=(\\{[^`]+\\})\\)`")
)

func parseQualRecallCall(t *testing.T, line string) map[string]any {
	t.Helper()
	if m := qualRecallQueryRE.FindStringSubmatch(line); len(m) == 2 {
		return map[string]any{"query": m[1]}
	}
	if m := qualRecallHistoryRE.FindStringSubmatch(line); len(m) == 2 {
		var hist map[string]any
		testutil.FailErr(t, "unmarshal recall history call", json.Unmarshal([]byte(m[1]), &hist))
		return map[string]any{"history": hist}
	}
	t.Fatalf("no executable recall call on line: %s", line)
	return nil
}

func findContinuationSourceLine(t *testing.T, rendered, needle string) string {
	t.Helper()
	for _, line := range strings.Split(rendered, "\n") {
		if strings.HasPrefix(line, "- ") && strings.Contains(line, needle) {
			return line
		}
	}
	t.Fatalf("no continuation source line containing %q in:\n%s", needle, rendered)
	return ""
}

func qualCaptureDigest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return base64.RawURLEncoding.EncodeToString(sum[:12])
}

func assertAN06CaptureInvariant(t *testing.T, path string) (rows, refs, fullBodies int) {
	t.Helper()
	const markerPrefix = "[capture-body "
	f, err := os.Open(path)
	testutil.FailErr(t, "open debug capture", err)
	defer func() { _ = f.Close() }()

	type captureEntry struct {
		Messages []wire.Message `json:"messages"`
	}
	seen := make(map[string]struct{})
	checkField := func(rowIdx, msgIdx int, kind, field string) {
		if strings.HasPrefix(field, markerPrefix) && strings.HasSuffix(field, "]") {
			rest := strings.TrimPrefix(field, markerPrefix)
			space := strings.IndexByte(rest, ' ')
			if space <= 0 {
				t.Fatalf("row %d msg %d (%s): malformed body reference %q", rowIdx, msgIdx, kind, field)
			}
			digest := rest[:space]
			refs++
			if _, ok := seen[digest]; !ok {
				t.Fatalf("row %d msg %d (%s): dangling body reference %q (seen=%d)", rowIdx, msgIdx, kind, digest, len(seen))
			}
			return
		}
		if idx := strings.LastIndex(field, "\n"+markerPrefix); idx >= 0 && strings.HasSuffix(field, "]") {
			marker := field[idx+1+len(markerPrefix) : len(field)-1]
			if !strings.ContainsRune(marker, ' ') && marker != "" {
				body := field[:idx]
				if got := qualCaptureDigest(body); got != marker {
					t.Fatalf("row %d msg %d (%s): body digest mismatch tag=%q computed=%q", rowIdx, msgIdx, kind, marker, got)
				}
				fullBodies++
				seen[marker] = struct{}{}
			}
		}
	}

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var entry captureEntry
		testutil.FailErr(t, "decode capture jsonl row", json.Unmarshal(line, &entry))
		for msgIdx, msg := range entry.Messages {
			checkField(rows, msgIdx, "content", msg.Content)
			if msg.ToolResult != nil {
				checkField(rows, msgIdx, "tool_result", msg.ToolResult.Content)
			}
		}
		rows++
	}
	testutil.FailErr(t, "scan debug capture", sc.Err())
	return rows, refs, fullBodies
}

func TestAgentNotesAndContinuationCombinedQualification(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()

	workspace, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "eval workspace symlinks", err)

	readmeBody := "inventory-readme-line-1\ninventory-readme-line-2\n"
	jsonOutput := `{"service":"inventory","status":"ok","items":["alpha","beta"]}`
	longLines := make([]string, recall.BodyMaxLines+15)
	for i := range longLines {
		longLines[i] = fmt.Sprintf("bounded-log-line-%03d", i+1)
	}
	notesBody := "module-boundary-note-ok\n"

	testutil.FailErr(t, "write README.md", os.WriteFile(filepath.Join(workspace, "README.md"), []byte(readmeBody), 0o600))
	testutil.FailErr(t, "write payload.json", os.WriteFile(filepath.Join(workspace, "payload.json"), []byte(jsonOutput+"\n"), 0o600))
	testutil.FailErr(t, "write long-output.txt", os.WriteFile(filepath.Join(workspace, "long-output.txt"), []byte(strings.Join(longLines, "\n")+"\n"), 0o600))
	testutil.FailErr(t, "write notes.txt", os.WriteFile(filepath.Join(workspace, "notes.txt"), []byte(notesBody), 0o600))

	const (
		userSentence   = "preserve the wire format without mutating canonical rows."
		userRequest    = "Inspect the inventory module, check JSON output, and " + userSentence
		oversizedMark  = "oversized-step-marker"
		afterOversized = "after-oversized-marker"
	)

	// Fixture-supplied thinking summaries (empty assistant text on every tool call).
	// Exchange 3 carries a summary longer than 600 runes to verify tail clamping.
	longThinkingPrefix := strings.Repeat("earlier-deliberation-segment ", 28)
	longThinkingSuffix := "final-intent-before-step-3-command"
	thinkingSummaries := map[string]string{
		"call-00": "Checking README layout before running deeper probes.",
		"call-01": "Reading payload.json to confirm raw JSON serialization.",
		"call-02": "Reading long-output.txt to observe bounded output behavior.",
		"call-03": longThinkingPrefix + longThinkingSuffix,
		"call-05": "Running post-oversized verification step.",
		"call-06": "Verifying step six module note.",
		"call-07": "Verifying step seven module note.",
		"call-08": "Verifying step eight module note.",
		"call-09": "Verifying step nine module note.",
		"call-10": "Verifying step ten module note.",
		"call-11": "Verifying step eleven module note.",
		"call-12": "Post-compaction follow-up check one.",
		"call-13": "Post-compaction follow-up check two.",
	}
	thinkingSignatures := map[string]string{}
	for callID := range thinkingSummaries {
		thinkingSignatures[callID] = "sig-" + callID + "-fixture"
	}

	// Oversized command program larger than one entire summary page (SummaryInputTokens=1400 -> ~5600 runes).
	oversizedProgram := "echo " + oversizedMark + "; # " + strings.Repeat("oversized_program_segment_", 280)

	scriptedTurns := []qualAnthropicTurn{
		// Turn 1: 12 tool exchanges + completion answer.
		{Thinking: thinkingSummaries["call-00"], Signature: thinkingSignatures["call-00"], ToolID: "call-00", ToolName: "command", ToolArgs: map[string]any{"command": "cat README.md"}},
		{Thinking: thinkingSummaries["call-01"], Signature: thinkingSignatures["call-01"], ToolID: "call-01", ToolName: "command", ToolArgs: map[string]any{"command": "cat payload.json"}},
		{Thinking: thinkingSummaries["call-02"], Signature: thinkingSignatures["call-02"], ToolID: "call-02", ToolName: "command", ToolArgs: map[string]any{"command": "cat long-output.txt"}},
		{Thinking: thinkingSummaries["call-03"], Signature: thinkingSignatures["call-03"], ToolID: "call-03", ToolName: "command", ToolArgs: map[string]any{"command": "echo step-03 && cat notes.txt"}},
		// Exchange 4: no assistant text, no thinking, oversized command program larger than a summary page.
		{ToolID: "call-04", ToolName: "command", ToolArgs: map[string]any{"command": oversizedProgram}},
		// Exchange 5: immediately after oversized row, with signed thinking summary.
		{Thinking: thinkingSummaries["call-05"], Signature: thinkingSignatures["call-05"], ToolID: "call-05", ToolName: "command", ToolArgs: map[string]any{"command": "echo " + afterOversized}},
		{Thinking: thinkingSummaries["call-06"], Signature: thinkingSignatures["call-06"], ToolID: "call-06", ToolName: "command", ToolArgs: map[string]any{"command": "echo step-06 && cat notes.txt"}},
		{Thinking: thinkingSummaries["call-07"], Signature: thinkingSignatures["call-07"], ToolID: "call-07", ToolName: "command", ToolArgs: map[string]any{"command": "echo step-07 && cat notes.txt"}},
		{Thinking: thinkingSummaries["call-08"], Signature: thinkingSignatures["call-08"], ToolID: "call-08", ToolName: "command", ToolArgs: map[string]any{"command": "echo step-08 && cat notes.txt"}},
		{Thinking: thinkingSummaries["call-09"], Signature: thinkingSignatures["call-09"], ToolID: "call-09", ToolName: "command", ToolArgs: map[string]any{"command": "echo step-09 && cat notes.txt"}},
		{Thinking: thinkingSummaries["call-10"], Signature: thinkingSignatures["call-10"], ToolID: "call-10", ToolName: "command", ToolArgs: map[string]any{"command": "echo step-10 && cat notes.txt"}},
		{Thinking: thinkingSummaries["call-11"], Signature: thinkingSignatures["call-11"], ToolID: "call-11", ToolName: "command", ToolArgs: map[string]any{"command": "echo step-11 && cat notes.txt"}},
		{Text: "Initial twelve exchanges complete."},
		// Turn 2 (after compaction): two further exchanges + final answer.
		{Thinking: thinkingSummaries["call-12"], Signature: thinkingSignatures["call-12"], ToolID: "call-12", ToolName: "command", ToolArgs: map[string]any{"command": "echo post-compact-1"}},
		{Thinking: thinkingSummaries["call-13"], Signature: thinkingSignatures["call-13"], ToolID: "call-13", ToolName: "command", ToolArgs: map[string]any{"command": "echo post-compact-2"}},
		{Text: "Final qualification answer."},
	}

	anthropicSrv := newScriptedAnthropicServer(t, scriptedTurns)

	storeDir := t.TempDir()
	capturePath := filepath.Join(t.TempDir(), "an07-llm-requests.jsonl")
	observability.CloseLLMDebug()
	t.Cleanup(observability.CloseLLMDebug)

	t.Setenv("LYCAON_LLM_MOCK", "")
	t.Setenv("ANTHROPIC_API_KEY", "test-anthropic-key")
	t.Setenv("LYCAON_LLM_DEBUG", "1")
	t.Setenv("LYCAON_LLM_DEBUG_FILE", capturePath)

	writeAnthropicLocalCatalog(t, storeDir, anthropicSrv.URL())

	h := BuildForTestAt(t, storeDir)
	h.Start(t)

	llmSvc := h.Sessions.Manager.Coordinator.Model.LLMService
	testutil.FailErr(t, "configure anthropic coordinator model", llmSvc.Policy.PutGlobal(llm.ModelPolicy{
		Coordinator: llm.ModelRef{ProviderID: "anthropic", Model: "claude-opus-5-5"},
	}))

	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{
		ProviderID: "anthropic",
		Model:      "claude-opus-5-5",
		Posture:    wire.SessionPostureBuild,
	}, workspace)
	testutil.FailErr(t, "create anthropic harness session", err)
	ownerCtx := h.OwnerCtx(t, ctx)

	// --- Phase 1: Turn 1 (12 tool exchanges + completion) ---
	_, err = h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, userRequest)
	testutil.FailErr(t, "turn 1 prompt", err)

	turn1RawReqs, turn1ParsedReqs := anthropicSrv.Snapshot()
	if len(turn1ParsedReqs) != 13 {
		t.Fatalf("turn 1 provider calls = %d, want 13", len(turn1ParsedReqs))
	}
	for i, req := range turn1ParsedReqs {
		if req.Thinking == nil || req.Thinking.Type != "adaptive" || req.Thinking.Display != "summarized" {
			t.Fatalf("provider request %d (model=%q tools=%d) thinking = %+v, want type=adaptive display=summarized", i, req.Model, len(req.Tools), req.Thinking)
		}
	}

	// Verify stored canonical messages: no assistant text contains a supplied summary,
	// each tool-call message's reasoning text equals its supplied summary, and replayed
	// thinking blocks are byte-identical.
	canonicalAfterT1, err := h.Store.Transcript.GetMessages(ownerCtx, sess.ID)
	testutil.FailErr(t, "get canonical messages after turn 1", err)

	turn1ThinkingCallIDs := []string{
		"call-00", "call-01", "call-02", "call-03",
		"call-05", "call-06", "call-07", "call-08", "call-09", "call-10", "call-11",
	}
	storedDetails := map[string]json.RawMessage{}
	hostCallIDs := map[string]string{}
	for _, msg := range canonicalAfterT1 {
		if msg.Role != wire.MessageRoleAssistant {
			continue
		}
		for callID, summary := range thinkingSummaries {
			if strings.Contains(msg.Content, summary) {
				t.Fatalf("assistant message %s leaked thinking summary %s into Content", msg.ID, callID)
			}
		}
		for _, tc := range msg.ToolCalls {
			wireID := tc.WireID
			if wireID == "" {
				wireID = tc.ID
			}
			wantSummary, ok := thinkingSummaries[wireID]
			if !ok {
				continue
			}
			if msg.Content != "" {
				t.Fatalf("tool-call message %s (%s) assistant text = %q, want empty", msg.ID, wireID, msg.Content)
			}
			if msg.ModelReasoning == nil || msg.ModelReasoning.Text != wantSummary {
				t.Fatalf("tool-call message %s (%s) reasoning text = %+v, want %q", msg.ID, wireID, msg.ModelReasoning, wantSummary)
			}
			if len(msg.ModelReasoning.Details) != 1 {
				t.Fatalf("tool-call message %s (%s) reasoning details len = %d, want 1", msg.ID, wireID, len(msg.ModelReasoning.Details))
			}
			storedDetails[wireID] = msg.ModelReasoning.Details[0]
			hostCallIDs[wireID] = tc.ID
		}
	}
	for _, callID := range turn1ThinkingCallIDs {
		if len(storedDetails[callID]) == 0 {
			t.Fatalf("missing canonical tool-call message for %s", callID)
		}
	}
	var canonicalJSONToolPayload string
	for _, msg := range canonicalAfterT1 {
		if msg.Role == wire.MessageRoleTool && msg.ToolResult != nil && msg.ToolResult.ToolCallID == hostCallIDs["call-01"] {
			canonicalJSONToolPayload = msg.ToolResult.Content
			break
		}
	}
	if canonicalJSONToolPayload == "" || !strings.Contains(canonicalJSONToolPayload, "inventory") {
		t.Fatalf("missing canonical JSON tool output for call-01: %q", canonicalJSONToolPayload)
	}

	// Verify replayed thinking blocks in the final Turn 1 request (index 12) are byte-identical
	// to the stored signed blocks from the streamed responses.
	replayedTurn1Blocks := extractThinkingBlocksFromRequest(t, turn1ParsedReqs[len(turn1ParsedReqs)-1])
	if len(replayedTurn1Blocks) != len(turn1ThinkingCallIDs) {
		t.Fatalf("replayed thinking block count = %d, want %d", len(replayedTurn1Blocks), len(turn1ThinkingCallIDs))
	}
	for i, callID := range turn1ThinkingCallIDs {
		if !bytes.Equal(replayedTurn1Blocks[i], storedDetails[callID]) {
			t.Fatalf("replayed thinking block %d (%s) mismatch:\ngot:  %s\nwant: %s", i, callID, replayedTurn1Blocks[i], storedDetails[callID])
		}
		var blk qualAnthropicContentBlock
		testutil.FailErr(t, "decode replayed thinking block "+callID, json.Unmarshal(replayedTurn1Blocks[i], &blk))
		if blk.Type != "thinking" || blk.Signature != thinkingSignatures[callID] || blk.Thinking != thinkingSummaries[callID] {
			t.Fatalf("replayed thinking block %s fields = %+v, want sig=%q thinking=%q", callID, blk, thinkingSignatures[callID], thinkingSummaries[callID])
		}
	}
	_ = turn1RawReqs

	// Verify briefing purpose manifest for each tool call with reasoning carries
	// a reasoning item equal to the summary's tail and QualityReasoningIncluded.
	causalReader := briefingstore.NewCausal(h.DB)
	for _, callID := range turn1ThinkingCallIDs {
		hostID := hostCallIDs[callID]
		cause, err := causalReader.ReadActionCause(ownerCtx, briefing.ActionRef{SessionID: sess.ID, ToolCallID: hostID})
		testutil.FailErr(t, "read action cause for "+callID, err)
		if !cause.Found {
			t.Fatalf("action cause not found for %s (hostID=%s)", callID, hostID)
		}
		ev := briefing.ActionEvidence{
			Action: briefing.ActionFacts{Tool: cause.Call.Name, CallRef: "tool_call:" + hostID, Session: sess.ID},
		}
		briefing.ApplyCause(&ev, cause)
		section, err := briefing.PurposeSection(ownerCtx, ev)
		testutil.FailErr(t, "build purpose section for "+callID, err)

		if !slices.Contains(section.Quality, briefing.QualityReasoningIncluded) {
			t.Fatalf("purpose section for %s missing %q: quality=%v", callID, briefing.QualityReasoningIncluded, section.Quality)
		}
		var reasoningItem *briefing.Item
		for i := range section.Manifest.Items {
			if section.Manifest.Items[i].SourceKind == briefing.SourceReasoning {
				reasoningItem = &section.Manifest.Items[i]
				break
			}
		}
		if reasoningItem == nil {
			t.Fatalf("purpose manifest for %s missing reasoning item", callID)
		}
		wantTail := tailRunes(thinkingSummaries[callID], 600)
		if reasoningItem.Text != wantTail {
			t.Fatalf("purpose manifest reasoning tail for %s mismatch:\ngot len=%d %q\nwant len=%d %q",
				callID, len([]rune(reasoningItem.Text)), reasoningItem.Text, len([]rune(wantTail)), wantTail)
		}
	}

	// --- Phase 2: Forced compaction — refusal of `pending` array, then controlled 3-array acceptance ---
	qualCompactCfg := compaction.DefaultCompactionConfig()
	qualCompactCfg.WindowSource = compaction.WindowSourceExplicit
	qualCompactCfg.ModelContextWindow = 4096
	qualCompactCfg.HardCeilingTokens = 3072
	qualCompactCfg.TargetTokens = 512
	qualCompactCfg.TargetTokensPct = 0
	qualCompactCfg.KeepRecentMessages = 1
	qualCompactCfg.SessionMinSavingsTokens = 1
	qualCompactCfg.SummaryInputTokens = 1400
	qualCompactCfg.SummaryRetryInputTokens = 1000
	qualCompactCfg.SummaryMessageTokens = 650
	qualCompactCfg.ChunkMaxPerPass = 12
	qualCompactCfg.ChunkTokenThreshold = 100_000

	histSvc := h.Sessions.Manager.Runner.History
	histSvc.Limits = limits.New(settings.DefaultSessionLimits(), nil)

	// 2a. Controlled reply with a `pending` array is refused and deterministic baseline is published.
	pendingSummarizer := &controlledQualSummarizer{
		revision: "an07-pending-refuse",
		replyFn: func(int, string) (string, error) {
			return `{"facts":["Inventory checked."],"completed":["Read README.md"],"pending":["Re-verify payload.json"],"reacquire":[]}`, nil
		},
	}
	pendingCompactor := compaction.NewSimpleCompactor(qualCompactCfg, pendingSummarizer)
	pendingRecallCtx := toolreach.WithRequest(ownerCtx, promptstest.StockToolReach(t, recall.ToolName))
	_, pendingReport, err := pendingCompactor.Compact(pendingRecallCtx, compaction.SessionInfo{
		ID:              sess.ID + "-pending-check",
		RecallAvailable: true,
	}, compaction.ContextMessagesFromAPI(canonicalAfterT1), 512)
	testutil.FailErr(t, "compact with pending array", err)
	if !pendingReport.SessionCompacted || pendingReport.Continuation == nil {
		t.Fatalf("pending-refusal compaction did not publish baseline: %+v", pendingReport)
	}
	if pendingReport.Continuation.Reason != "references_only" {
		t.Fatalf("pending-array reply reason = %q, want references_only", pendingReport.Continuation.Reason)
	}
	if len(pendingReport.Continuation.Summary.Facts) != 0 || len(pendingReport.Continuation.Summary.Completed) != 0 || len(pendingReport.Continuation.Summary.Reacquire) != 0 {
		t.Fatalf("refused pending reply leaked items into summary: %+v", pendingReport.Continuation.Summary)
	}
	if len(pendingReport.Continuation.Sources) == 0 {
		t.Fatal("deterministic baseline lost recorded sources")
	}

	// 2b. Controlled 3-array reply (including a fact copying a sentence from the user request) is accepted.
	const (
		acceptedCompleted = "Inspected README.md, payload.json, long-output.txt, and step notes."
		acceptedReacquire = "payload.json output via recall when exact JSON fields are needed."
	)
	acceptedSummarizer := &controlledQualSummarizer{
		revision: "an07-valid-3-array",
		replyFn: func(callIdx int, _ string) (string, error) {
			fact := fmt.Sprintf("Page %d observed inventory command outputs.", callIdx+1)
			if callIdx == 0 {
				fact = userSentence
			}
			raw, err := json.Marshal(map[string][]string{
				"facts":     {fact},
				"completed": {acceptedCompleted},
				"reacquire": {acceptedReacquire},
			})
			return string(raw), err
		},
	}
	histSvc.SetCompactor(compaction.NewSimpleCompactor(qualCompactCfg, acceptedSummarizer))
	acceptedReport := forceCompactSettled(t, ctx, h, sess.ID)
	if !acceptedReport.SessionCompacted {
		t.Fatalf("accepted compaction report = %+v", acceptedReport)
	}

	viewAccepted, ok, err := h.Store.Compaction.GetCompactionView(ownerCtx, sess.ID)
	testutil.FailErr(t, "get view after accepted compaction", err)
	if !ok || viewAccepted.Continuation == nil || viewAccepted.Continuation.Reason != "summarized" {
		t.Fatalf("expected summarized continuation view, got ok=%v view=%+v", ok, viewAccepted)
	}
	if viewAccepted.Generation <= acceptedReport.CompactionGeneration {
		t.Fatalf("accepted compaction generation = %d, want > baseline %d", viewAccepted.Generation, acceptedReport.CompactionGeneration)
	}

	// Assert summariser page invariants:
	// - multiple pages within ChunkMaxPerPass
	// - each covered row's payload rendered unescaped (JSON tool output verbatim, not double-escaped)
	// - zero supplied reasoning summaries leaked into any summariser input
	// - oversized command row split across pages and rows after it consumed in order
	summCalls := acceptedSummarizer.Snapshot()
	if len(summCalls) < 2 || len(summCalls) > qualCompactCfg.ChunkMaxPerPass {
		t.Fatalf("summariser calls = %d, want in [2..%d]", len(summCalls), qualCompactCfg.ChunkMaxPerPass)
	}
	oversizedPart1Page, oversizedPart2Page, afterOversizedPage := -1, -1, -1
	jsonUnescapedCount := 0
	for i, call := range summCalls {
		for callID, summary := range thinkingSummaries {
			if strings.Contains(call.Input, summary) {
				t.Fatalf("summariser page %d leaked reasoning summary for %s", i, callID)
			}
		}
		if strings.Contains(call.Input, `\"state\":\"completed\"`) || strings.Contains(call.Input, `\\\"service\\\"`) {
			t.Fatalf("summariser page %d double-escaped JSON tool output", i)
		}
		if strings.Contains(call.Input, canonicalJSONToolPayload) {
			jsonUnescapedCount++
		}
		if strings.Contains(call.Input, oversizedMark) && strings.Contains(call.Input, "part=1") && oversizedPart1Page < 0 {
			oversizedPart1Page = i
		}
		if strings.Contains(call.Input, "oversized_program_segment_") && strings.Contains(call.Input, "part=2") && oversizedPart2Page < 0 {
			oversizedPart2Page = i
		}
		if strings.Contains(call.Input, afterOversized) && afterOversizedPage < 0 {
			afterOversizedPage = i
		}
	}
	if jsonUnescapedCount != 1 {
		t.Fatalf("unescaped JSON output occurrences across summariser pages = %d, want 1", jsonUnescapedCount)
	}
	if oversizedPart1Page < 0 || oversizedPart2Page < 0 || oversizedPart2Page < oversizedPart1Page {
		t.Fatalf("oversized command row was not split across parts/pages: part1Page=%d part2Page=%d", oversizedPart1Page, oversizedPart2Page)
	}
	if afterOversizedPage < oversizedPart2Page {
		t.Fatalf("row after oversized command was not consumed in order: afterPage=%d part2Page=%d", afterOversizedPage, oversizedPart2Page)
	}

	// Assert 3-array reply lines (including the copied user-request sentence) appear in the continuation record.
	var factTexts, completedTexts, reacquireTexts []string
	for _, it := range viewAccepted.Continuation.Summary.Facts {
		factTexts = append(factTexts, it.Text)
	}
	for _, it := range viewAccepted.Continuation.Summary.Completed {
		completedTexts = append(completedTexts, it.Text)
	}
	for _, it := range viewAccepted.Continuation.Summary.Reacquire {
		reacquireTexts = append(reacquireTexts, it.Text)
	}
	if !slices.Contains(factTexts, userSentence) {
		t.Fatalf("continuation facts missing copied user-request sentence: %v", factTexts)
	}
	if !slices.Contains(completedTexts, acceptedCompleted) || !slices.Contains(reacquireTexts, acceptedReacquire) {
		t.Fatalf("continuation missing accepted completed/reacquire lines: completed=%v reacquire=%v", completedTexts, reacquireTexts)
	}

	// Verify continuation record carries untrusted data authority (never user authority)
	// and pinned user request retains byte-identical text + user authority.
	projectedView := transcript.Project(viewAccepted.Messages)
	foundPinned, foundRecord := false, false
	for _, msg := range projectedView {
		if msg.Role == wire.MessageRoleUser && msg.Content == userRequest {
			foundPinned = true
			if msg.Authority != wire.ContentAuthorityUser {
				t.Fatalf("pinned user request authority = %q, want user", msg.Authority)
			}
		}
		if messageview.IsCompactionSummary(msg.ContentParts) {
			foundRecord = true
			if msg.Authority != wire.ContentAuthorityNone {
				t.Fatalf("continuation record authority = %q, want none", msg.Authority)
			}
		}
	}
	if !foundPinned || !foundRecord {
		t.Fatalf("projected view missing pinned request or continuation record: foundPinned=%v foundRecord=%v", foundPinned, foundRecord)
	}

	// --- Phase 3: Turn 2 (two further exchanges + final answer after compaction) ---
	_, err = h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "Run the two follow-up checks and summarize.")
	testutil.FailErr(t, "turn 2 prompt", err)

	_, allParsedReqs := anthropicSrv.Snapshot()
	if len(allParsedReqs) != 16 {
		t.Fatalf("total provider calls after turn 2 = %d, want 16 (13 + 3)", len(allParsedReqs))
	}
	for i := 13; i < len(allParsedReqs); i++ {
		if allParsedReqs[i].Thinking == nil || allParsedReqs[i].Thinking.Type != "adaptive" || allParsedReqs[i].Thinking.Display != "summarized" {
			t.Fatalf("turn 2 provider request %d thinking = %+v, want adaptive+summarized", i, allParsedReqs[i].Thinking)
		}
	}
	// Verify the pinned original user request appears byte-identically in Turn 2's first request.
	reqTurn2FirstRaw, _ := anthropicSrv.Snapshot()
	if !bytes.Contains(reqTurn2FirstRaw[13], []byte(userRequest)) {
		t.Fatal("turn 2 provider request lost byte-identical pinned user request")
	}

	// --- Phase 4: Full-summary eviction + evicted page sources marked `reference` ---
	// Seed enough exchanges to span >= 3 pages of 8 facts (>= 24 facts total,
	// exceeding the 16-fact cap) with empty completed/reacquire arrays so evicted
	// pages keep zero surviving items in any array.
	evictWorkspace, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "eval eviction workspace symlinks", err)
	evictSess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{
		ProviderID: "anthropic",
		Model:      "claude-opus-5-5",
		Posture:    wire.SessionPostureBuild,
	}, evictWorkspace)
	testutil.FailErr(t, "create eviction session", err)
	exitZero := 0
	var evictSeed []wire.Message
	for i := 1; i <= 14; i++ {
		callID := fmt.Sprintf("evict-call-%02d", i)
		evictSeed = append(evictSeed,
			wire.Message{
				ID:        fmt.Sprintf("evict-asst-%02d", i),
				Role:      wire.MessageRoleAssistant,
				ToolCalls: []wire.ToolCall{{ID: callID, Name: "command", Args: map[string]any{"command": fmt.Sprintf("echo evict-step-%02d", i)}}},
			},
			wire.Message{
				ID:              fmt.Sprintf("evict-tool-%02d", i),
				Role:            wire.MessageRoleTool,
				EvidenceHandles: []string{fmt.Sprintf("command#%d", i)},
				ToolResult: &wire.ToolResult{
					ToolCallID:     callID,
					Tool:           "command",
					Outcome:        wire.ToolResultOutcomeCompleted,
					Content:        fmt.Sprintf("evict-step-%02d output: %s", i, strings.Repeat("measurement-data ", 160)),
					Invocation:     &wire.InvocationReceipt{ID: fmt.Sprintf("evict-rcpt-%02d", i), ToolCallID: callID, Tool: "command", Invoked: true, Status: "completed", SourceVerdict: "passed"},
					CommandProgram: &wire.CommandProgramReceipt{ID: fmt.Sprintf("evict-prog-%02d", i), ParentReceiptID: fmt.Sprintf("evict-rcpt-%02d", i), State: "completed", StatusCode: &exitZero},
				},
			},
		)
	}
	evictSeed = append(evictSeed, wire.Message{ID: "evict-tail", Role: wire.MessageRoleUser, Content: "continue eviction test", ContextPinned: true})
	testutil.FailErr(t, "append eviction seed", h.Store.Transcript.AppendMessages(ownerCtx, evictSess.ID, evictSeed...))

	evictCfg := qualCompactCfg
	evictCfg.SummaryInputTokens = 1100
	evictCfg.SummaryRetryInputTokens = 900
	evictCfg.SummaryMessageTokens = 550
	evictCfg.ChunkMaxPerPass = 12
	var evictMu sync.Mutex
	var allEvictFacts []string
	var evictPageInputs []string
	var evictCallCount atomic.Int32
	evictSummarizer := &controlledQualSummarizer{
		revision: "an07-eviction",
		replyFn: func(callIdx int, input string) (string, error) {
			evictCallCount.Add(1)
			facts := make([]string, 8)
			for j := range 8 {
				facts[j] = fmt.Sprintf("Eviction page %d fact %d", callIdx+1, j+1)
			}
			evictMu.Lock()
			allEvictFacts = append(allEvictFacts, facts...)
			evictPageInputs = append(evictPageInputs, input)
			evictMu.Unlock()
			raw, err := json.Marshal(map[string][]string{
				"facts":     facts,
				"completed": {},
				"reacquire": {},
			})
			return string(raw), err
		},
	}
	histSvc.SetCompactor(compaction.NewSimpleCompactor(evictCfg, evictSummarizer))
	_ = forceCompactSettled(t, ctx, h, evictSess.ID)

	evictView, ok, err := h.Store.Compaction.GetCompactionView(ownerCtx, evictSess.ID)
	testutil.FailErr(t, "get eviction view", err)
	if !ok || evictView.Continuation == nil {
		t.Fatalf("expected eviction continuation view, got ok=%v", ok)
	}
	evictPages := int(evictCallCount.Load())
	if evictPages < 3 {
		t.Fatalf("eviction pass used %d pages, want >= 3 to exceed the 16-fact cap", evictPages)
	}
	wantRetainedEvictFacts := allEvictFacts[len(allEvictFacts)-16:]
	gotEvictFacts := make([]string, 0, len(evictView.Continuation.Summary.Facts))
	for _, it := range evictView.Continuation.Summary.Facts {
		gotEvictFacts = append(gotEvictFacts, it.Text)
	}
	if !slices.Equal(gotEvictFacts, wantRetainedEvictFacts) {
		t.Fatalf("after full-summary merge, facts = %v, want retained tail %v", gotEvictFacts, wantRetainedEvictFacts)
	}
	// Pages [0 .. evictPages-3] had all 8 of their facts evicted; pages [evictPages-2 .. evictPages-1] survive.
	firstSurvivingPage := evictPages - 2
	var sawEvictedReference, sawSurvivingSummary bool
	for _, src := range evictView.Continuation.Sources {
		inEvicted, inSurviving := false, false
		for pageIdx, pageText := range evictPageInputs {
			if strings.Contains(pageText, "message_id="+src.MessageID) {
				if pageIdx < firstSurvivingPage {
					inEvicted = true
				} else {
					inSurviving = true
				}
			}
		}
		switch {
		case inEvicted && !inSurviving:
			if src.Disposition != "reference" {
				t.Fatalf("evicted-only source %s disposition = %q, want reference", src.MessageID, src.Disposition)
			}
			sawEvictedReference = true
		case inEvicted && inSurviving:
			if src.Disposition != "partial_summary_and_reference" {
				t.Fatalf("split source %s disposition = %q, want partial_summary_and_reference", src.MessageID, src.Disposition)
			}
			sawSurvivingSummary = true
		case !inEvicted && inSurviving:
			if src.Disposition != "summary_and_reference" {
				t.Fatalf("surviving-only source %s disposition = %q, want summary_and_reference", src.MessageID, src.Disposition)
			}
			sawSurvivingSummary = true
		}
	}
	if !sawEvictedReference || !sawSurvivingSummary {
		t.Fatalf("eviction dispositions missing expected split: sawEvictedReference=%v sawSurvivingSummary=%v", sawEvictedReference, sawSurvivingSummary)
	}

	// --- Phase 5: Close and reopen SQLite store/session before exercising recovery ---
	genBeforeClose := viewAccepted.Generation
	testutil.FailErr(t, "close initial host before reopen", h.Close())

	reopened := BuildForTestAt(t, storeDir)
	reopened.Start(t)
	reopenCtx := reopened.OwnerCtx(t, ctx)

	reopenedView, ok, err := reopened.Store.Compaction.GetCompactionView(reopenCtx, sess.ID)
	testutil.FailErr(t, "get compaction view after reopen", err)
	if !ok || reopenedView.Continuation == nil || reopenedView.Generation != genBeforeClose {
		t.Fatalf("reopen did not preserve continuation view: ok=%v gotGen=%d wantGen=%d", ok, reopenedView.Generation, genBeforeClose)
	}

	recallCtx := toolreach.WithRequest(reopenCtx, promptstest.StockToolReach(t, recall.ToolName))
	detailedRec := *reopenedView.Continuation
	detailedRec.Window = 32768
	detailedRec.RenderTokens = 0
	renderedRecord, err := compaction.RenderContinuation(recallCtx, &detailedRec, true, 0)
	testutil.FailErr(t, "render continuation record after reopen", err)
	if detailedRec.Level != "detailed" {
		t.Fatalf("detailed continuation level = %q, want detailed", detailedRec.Level)
	}

	// Unavailable CT05/CT09 routes must never be advertised.
	for _, forbidden := range []string{"result_file", "output_view", "read_result"} {
		if strings.Contains(renderedRecord, forbidden) {
			t.Fatalf("rendered continuation advertised unavailable route %q:\n%s", forbidden, renderedRecord)
		}
	}

	// Full handle recovery via rendered recall call through the real recall tool.
	reopenedSess, err := reopened.Store.Sessions.Get(reopenCtx, sess.ID)
	testutil.FailErr(t, "get reopened session", err)
	recallToolCtx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sess.ID, ProjectID: reopenedSess.ProjectID},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}

	findBodyHit := func(res recall.Result) *recall.Hit {
		for i := range res.Hits {
			if len(res.Hits[i].Body) > 0 {
				return &res.Hits[i]
			}
		}
		return nil
	}

	jsonLine := findContinuationSourceLine(t, renderedRecord, "cat payload.json")
	if !strings.Contains(jsonLine, "exit 0") && !strings.Contains(jsonLine, "passed") {
		t.Fatalf("payload.json line missing outcome on same line: %s", jsonLine)
	}
	jsonRecallArgs := parseQualRecallCall(t, jsonLine)
	rawJSONRecall, err := reopened.ToolRegistry.Run(recallCtx, recall.ToolName, jsonRecallArgs, recallToolCtx)
	testutil.FailErr(t, "run recall for payload.json after reopen", err)
	var jsonRecallRes recall.Result
	testutil.FailErr(t, "decode payload.json recall result", json.Unmarshal([]byte(rawJSONRecall), &jsonRecallRes))
	jsonBodyHit := findBodyHit(jsonRecallRes)
	if jsonRecallRes.Resolution != recall.ResolutionMatched || len(jsonRecallRes.Hits) == 0 || jsonBodyHit == nil {
		t.Fatalf("payload.json recall mismatch: %+v", jsonRecallRes)
	}
	if jsonBodyHit.BodyTruncated || !strings.Contains(strings.Join(jsonBodyHit.Body, "\n"), jsonOutput) {
		t.Fatalf("payload.json full handle recall body mismatch: truncated=%v body=%v", jsonBodyHit.BodyTruncated, jsonBodyHit.Body)
	}

	// Bounded evidence check separately: long-output.txt returns BodyTruncated=true at recall.BodyMaxLines.
	longLine := findContinuationSourceLine(t, renderedRecord, "cat long-output.txt")
	longRecallArgs := parseQualRecallCall(t, longLine)
	rawLongRecall, err := reopened.ToolRegistry.Run(recallCtx, recall.ToolName, longRecallArgs, recallToolCtx)
	testutil.FailErr(t, "run recall for long-output.txt after reopen", err)
	var longRecallRes recall.Result
	testutil.FailErr(t, "decode long-output.txt recall result", json.Unmarshal([]byte(rawLongRecall), &longRecallRes))
	longBodyHit := findBodyHit(longRecallRes)
	if longRecallRes.Resolution != recall.ResolutionMatched || len(longRecallRes.Hits) == 0 || longBodyHit == nil {
		t.Fatalf("long-output.txt recall mismatch: %+v", longRecallRes)
	}
	if !longBodyHit.BodyTruncated || len(longBodyHit.Body) > recall.BodyMaxLines {
		t.Fatalf("long-output.txt bounded evidence mismatch: truncated=%v len=%d max=%d",
			longBodyHit.BodyTruncated, len(longBodyHit.Body), recall.BodyMaxLines)
	}
	if longBodyHit.Record == nil || longBodyHit.Record.Format != "record" {
		t.Fatalf("long-output.txt bounded evidence missing canonical record request: %+v", longBodyHit.Record)
	}

	// AN08 + AN09 combined interaction: at compact level (Window < 16384),
	// newest tail summary items render alongside unified single-line recovery
	// sources (capped at 4, no duplicate handles, oldest descriptions dropped
	// before lines under a tight token budget).
	reopenedEvictView, ok, err := reopened.Store.Compaction.GetCompactionView(reopenCtx, evictSess.ID)
	testutil.FailErr(t, "get eviction view after reopen", err)
	if !ok || reopenedEvictView.Continuation == nil {
		t.Fatalf("expected persisted eviction view after reopen, got ok=%v", ok)
	}
	compactRec := *reopenedEvictView.Continuation
	compactRec.Window = 12000
	compactRec.RenderTokens = 0
	compactRendered, err := compaction.RenderContinuation(recallCtx, &compactRec, true, 0)
	testutil.FailErr(t, "render compact continuation after reopen", err)
	if compactRec.Level != "compact" {
		t.Fatalf("compact continuation level = %q, want compact", compactRec.Level)
	}
	newest2Facts := wantRetainedEvictFacts[len(wantRetainedEvictFacts)-2:]
	for _, wantFact := range newest2Facts {
		if !strings.Contains(compactRendered, wantFact) {
			t.Fatalf("compact continuation missing newest tail fact %q:\n%s", wantFact, compactRendered)
		}
	}
	if strings.Contains(compactRendered, allEvictFacts[0]) || strings.Contains(compactRendered, wantRetainedEvictFacts[0]) {
		t.Fatalf("compact continuation retained older fact:\n%s", compactRendered)
	}
	compactBudget := min(4096, max(192, compactRec.Window/8))
	if gotTokens := tokenest.FromUnitCount(len(compactRendered), tokenest.DefaultDivisor); gotTokens > compactBudget {
		t.Fatalf("compact continuation tokens = %d, exceeds budget %d", gotTokens, compactBudget)
	}
	seenHandles := map[string]bool{}
	compactSourceLines := 0
	handleRE := regexp.MustCompile("`(command#[0-9]+)`")
	for _, line := range strings.Split(compactRendered, "\n") {
		if !strings.HasPrefix(line, "- ") || !strings.Contains(line, "recall(") {
			continue
		}
		compactSourceLines++
		for _, m := range handleRE.FindAllStringSubmatch(line, -1) {
			if seenHandles[m[1]] {
				t.Fatalf("compact continuation duplicated handle %q:\n%s", m[1], compactRendered)
			}
			seenHandles[m[1]] = true
		}
	}
	if compactSourceLines == 0 || compactSourceLines > 4 {
		t.Fatalf("compact continuation source lines = %d, want in [1..4]:\n%s", compactSourceLines, compactRendered)
	}
	// Under a tight budget, oldest source descriptions drop before any source line is dropped.
	tightRec := compactRec
	tightRendered, err := compaction.RenderContinuation(recallCtx, &tightRec, true, 220)
	testutil.FailErr(t, "render tight compact continuation", err)
	if gotTokens := tokenest.FromUnitCount(len(tightRendered), tokenest.DefaultDivisor); gotTokens > 220 {
		t.Fatalf("tight continuation tokens = %d, exceeds explicit budget 220", gotTokens)
	}
	if tightRec.Level == "compact" {
		tightSourceLines := 0
		for _, line := range strings.Split(tightRendered, "\n") {
			if strings.HasPrefix(line, "- ") && strings.Contains(line, "recall(") {
				tightSourceLines++
			}
		}
		if tightSourceLines != compactSourceLines {
			t.Fatalf("tight compact dropped lines (%d -> %d) instead of dropping oldest descriptions first", compactSourceLines, tightSourceLines)
		}
		if strings.Contains(tightRendered, "evict-step-01") && !strings.Contains(tightRendered, "evict-step-14") {
			t.Fatalf("tight compact dropped newer description while keeping older description:\n%s", tightRendered)
		}
	}

	// --- Phase 6: Stored view in previous ContinuationFormat is rebuilt once on reopen ---
	staleView := *reopenedView
	staleCont := *reopenedView.Continuation
	staleCont.Format = messageview.ContinuationFormat - 1
	staleView.Continuation = &staleCont
	staleView.Generation = reopenedView.Generation + 1
	testutil.FailErr(t, "seed previous ContinuationFormat view", reopened.Store.Compaction.PutCompactionView(reopenCtx, sess.ID, staleView))
	testutil.FailErr(t, "close reopened host before format rebuild", reopened.Close())

	reopenFmt1 := BuildForTestAt(t, storeDir)
	reopenFmt1.Start(t)
	reopenFmt1Ctx := reopenFmt1.OwnerCtx(t, ctx)
	if _, ok, err := reopenFmt1.Store.Compaction.GetCompactionView(reopenFmt1Ctx, sess.ID); err != nil || ok {
		t.Fatalf("previous ContinuationFormat view was not rejected on reopen: ok=%v err=%v", ok, err)
	}
	rebuildSummarizer := &controlledQualSummarizer{
		revision: "an07-format-rebuild",
		replyFn: func(int, string) (string, error) {
			return `{"facts":["Rebuilt continuation in current format."],"completed":[],"reacquire":[]}`, nil
		},
	}
	reopenFmt1.Sessions.Manager.Runner.History.Limits = limits.New(settings.DefaultSessionLimits(), nil)
	reopenFmt1.Sessions.Manager.Runner.History.SetCompactor(compaction.NewSimpleCompactor(qualCompactCfg, rebuildSummarizer))
	_ = forceCompactSettled(t, ctx, reopenFmt1, sess.ID)
	rebuiltView, ok, err := reopenFmt1.Store.Compaction.GetCompactionView(reopenFmt1Ctx, sess.ID)
	testutil.FailErr(t, "get rebuilt view", err)
	if !ok || rebuiltView.Continuation == nil || rebuiltView.Continuation.Format != messageview.ContinuationFormat {
		t.Fatalf("rebuilt view format mismatch: ok=%v view=%+v", ok, rebuiltView)
	}
	rebuildCalls := len(rebuildSummarizer.Snapshot())
	if rebuildCalls == 0 {
		t.Fatal("expected rebuild to invoke summariser")
	}
	rebuiltGen := rebuiltView.Generation
	testutil.FailErr(t, "close reopenFmt1", reopenFmt1.Close())

	reopenFmt2 := BuildForTestAt(t, storeDir)
	reopenFmt2.Start(t)
	reopenFmt2Ctx := reopenFmt2.OwnerCtx(t, ctx)
	reusedAfterRebuild, ok, err := reopenFmt2.Store.Compaction.GetCompactionView(reopenFmt2Ctx, sess.ID)
	testutil.FailErr(t, "get view on second reopen after format rebuild", err)
	if !ok || reusedAfterRebuild.Generation != rebuiltGen || reusedAfterRebuild.Continuation.Format != messageview.ContinuationFormat {
		t.Fatalf("second reopen did not reuse rebuilt view: ok=%v gotGen=%d wantGen=%d", ok, reusedAfterRebuild.Generation, rebuiltGen)
	}

	// --- Phase 7: claude-opus-5-5 with saved thinking-off override stops with ThinkingOverrideError ---
	off := false
	reopenLLMSvc := reopenFmt2.Sessions.Manager.Coordinator.Model.LLMService
	testutil.FailErr(t, "save thinking-off override for claude-opus-5-5", reopenLLMSvc.Policy.PutGlobal(llm.ModelPolicy{
		Coordinator: llm.ModelRef{ProviderID: "anthropic", Model: "claude-opus-5-5"},
		ThinkingOverrides: []modelcall.ThinkingOverride{{
			ProviderID: "anthropic",
			Model:      "claude-opus-5-5",
			Mode:       "fixed",
			Enabled:    &off,
		}},
	}))
	providerCallsBeforeOverride := anthropicSrv.RequestCount()
	_, overrideErr := reopenFmt2.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "This turn must stop before calling Anthropic.")
	var thinkingErr *llm.ThinkingOverrideError
	if !errors.As(overrideErr, &thinkingErr) {
		t.Fatalf("thinking-off turn error = %v, want *llm.ThinkingOverrideError", overrideErr)
	}
	if thinkingErr.ProviderID != "anthropic" || thinkingErr.Model != "claude-opus-5-5" {
		t.Fatalf("ThinkingOverrideError = %+v, want anthropic/claude-opus-5-5", thinkingErr)
	}
	if got := anthropicSrv.RequestCount(); got != providerCallsBeforeOverride {
		t.Fatalf("provider received %d requests after thinking-off override, want 0", got-providerCallsBeforeOverride)
	}

	testutil.FailErr(t, "close reopenFmt2", reopenFmt2.Close())

	// --- Phase 8: Debug capture satisfies the AN06 body-reference invariant ---
	observability.CloseLLMDebug()
	captureRows, captureRefs, captureFullBodies := assertAN06CaptureInvariant(t, capturePath)
	if captureRows < 16 || captureFullBodies == 0 || captureRefs == 0 {
		t.Fatalf("unexpected debug capture counts: rows=%d fullBodies=%d refs=%d", captureRows, captureFullBodies, captureRefs)
	}

	t.Logf("AN07_QUALIFICATION_COUNTS provider_calls=%d summariser_calls=%d rebuild_calls=%d published_gen=%d capture_rows=%d capture_full=%d capture_refs=%d",
		anthropicSrv.RequestCount(), len(summCalls), rebuildCalls, rebuiltGen, captureRows, captureFullBodies, captureRefs)
}
