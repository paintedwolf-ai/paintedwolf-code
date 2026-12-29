package wiring

import (
	"bufio"
	"bytes"
	"cmp"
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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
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
	"github.com/lycaon/lycaon/internal/session/limits/limitstest"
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
	System   json.RawMessage   `json:"system"`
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

func extractAnthropicMessageTextBlocks(t *testing.T, raw json.RawMessage) []string {
	t.Helper()
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		return []string{single}
	}
	var parts []qualAnthropicContentBlock
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil
	}
	var out []string
	for _, p := range parts {
		if p.Type == "text" {
			out = append(out, p.Text)
		}
	}
	return out
}

type qualSummaryEntry struct {
	PageIdx   int
	MessageID string
	Ordinal   int
	Part      int
	More      bool
	Payload   string
}

var qualSummaryHeaderRE = regexp.MustCompile(`^- message_id=(\S+) ordinal=(\d+) part=(\d+) more=(true|false)\b`)

func parseSummaryPageEntries(t *testing.T, pageIdx int, input string) []qualSummaryEntry {
	t.Helper()
	lines := strings.Split(input, "\n")
	var entries []qualSummaryEntry
	var payloadLines []string
	flush := func(trimSectionFraming bool) {
		if len(entries) == 0 {
			return
		}
		if trimSectionFraming {
			// resume-user.md emits a newline after {% endfor %} plus a blank separator
			// line before the next "## " section (two template-framing empty lines).
			for range 2 {
				if len(payloadLines) > 0 && payloadLines[len(payloadLines)-1] == "" {
					payloadLines = payloadLines[:len(payloadLines)-1]
				}
			}
		}
		entries[len(entries)-1].Payload = strings.Join(payloadLines, "\n")
		payloadLines = nil
	}
	inCovered := false
	for _, line := range lines {
		if strings.HasPrefix(line, "## ") {
			if !inCovered {
				inCovered = true
				continue
			}
			flush(true)
			break
		}
		if !inCovered {
			continue
		}
		if m := qualSummaryHeaderRE.FindStringSubmatch(line); len(m) == 5 {
			flush(false)
			var ord, part int
			_, err := fmt.Sscanf(m[2]+" "+m[3], "%d %d", &ord, &part)
			testutil.FailErr(t, "parse summary entry header numbers", err)
			entries = append(entries, qualSummaryEntry{
				PageIdx:   pageIdx,
				MessageID: m[1],
				Ordinal:   ord,
				Part:      part,
				More:      m[4] == "true",
			})
			continue
		}
		if len(entries) > 0 {
			payloadLines = append(payloadLines, line)
		}
	}
	return entries
}

var (
	qualRecallQueryRE   = regexp.MustCompile("`recall\\(query=\"([^\"]+)\"\\)`")
	qualRecallHistoryRE = regexp.MustCompile("`recall\\(history=(\\{[^`]+\\})\\)`")
)

func parseAllQualRecallCalls(t *testing.T, text string) []map[string]any {
	t.Helper()
	var calls []map[string]any
	for _, m := range qualRecallQueryRE.FindAllStringSubmatch(text, -1) {
		if len(m) == 2 {
			calls = append(calls, map[string]any{"query": m[1]})
		}
	}
	for _, m := range qualRecallHistoryRE.FindAllStringSubmatch(text, -1) {
		if len(m) == 2 {
			var hist map[string]any
			testutil.FailErr(t, "unmarshal recall history call", json.Unmarshal([]byte(m[1]), &hist))
			calls = append(calls, map[string]any{"history": hist})
		}
	}
	if len(calls) == 0 {
		t.Fatalf("no executable recall call in: %s", text)
	}
	return calls
}

func verifyCanonicalReasoningAndPurpose(
	t *testing.T,
	ctx context.Context,
	causalReader *briefingstore.Causal,
	sessID string,
	callIDs []string,
	canonicalMsgs []wire.Message,
	thinkingSummaries map[string]string,
	storedDetails map[string]json.RawMessage,
	hostCallIDs map[string]string,
) {
	t.Helper()
	wantSet := make(map[string]bool, len(callIDs))
	for _, id := range callIDs {
		wantSet[id] = true
	}
	for _, msg := range canonicalMsgs {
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
			if !wantSet[wireID] {
				continue
			}
			wantSummary := thinkingSummaries[wireID]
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
	for _, callID := range callIDs {
		if len(storedDetails[callID]) == 0 {
			t.Fatalf("missing canonical tool-call message for %s", callID)
		}
		hostID := hostCallIDs[callID]
		cause, err := causalReader.ReadActionCause(ctx, briefing.ActionRef{SessionID: sessID, ToolCallID: hostID})
		testutil.FailErr(t, "read action cause for "+callID, err)
		if !cause.Found {
			t.Fatalf("action cause not found for %s (hostID=%s)", callID, hostID)
		}
		ev := briefing.ActionEvidence{
			Action: briefing.ActionFacts{Tool: cause.Call.Name, CallRef: "tool_call:" + hostID, Session: sessID},
		}
		briefing.ApplyCause(&ev, cause)
		section, err := briefing.PurposeSection(ctx, ev)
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
}

func qualCaptureDigest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return base64.RawURLEncoding.EncodeToString(sum[:12])
}

func assertCaptureBodyReferenceInvariant(t *testing.T, path string) (rows, refs, fullBodies int) {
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
	ctx := t.Context()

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
	oversizedProgram := "echo " + oversizedMark + "; # " + strings.Repeat("oversized_program_segment_", 320)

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
	capturePath := filepath.Join(t.TempDir(), "llm-requests.jsonl")
	observability.CloseLLMDebug()
	t.Cleanup(observability.CloseLLMDebug)

	t.Setenv("LYCAON_LLM_MOCK", "")
	t.Setenv("LYCAON_LLM_MANUAL", "")
	t.Setenv("ANTHROPIC_API_KEY", "test-anthropic-key")
	t.Setenv("LYCAON_LLM_DEBUG", "1")
	t.Setenv("LYCAON_LLM_DEBUG_FILE", capturePath)

	writeAnthropicLocalCatalog(t, storeDir, anthropicSrv.URL())

	h := BuildForTestAt(t, storeDir, WithModelFeedFixture())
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
	causalReader := briefingstore.NewCausal(h.DB)
	verifyCanonicalReasoningAndPurpose(t, ownerCtx, causalReader, sess.ID, turn1ThinkingCallIDs, canonicalAfterT1, thinkingSummaries, storedDetails, hostCallIDs)

	canonicalByID := make(map[string]wire.Message, len(canonicalAfterT1))
	var canonicalJSONToolPayload, jsonToolMsgID, oversizedCallMsgID, afterOversizedCallMsgID string
	for _, msg := range canonicalAfterT1 {
		canonicalByID[msg.ID] = msg
		if msg.Role == wire.MessageRoleTool && msg.ToolResult != nil && msg.ToolResult.ToolCallID == hostCallIDs["call-01"] {
			canonicalJSONToolPayload = msg.ToolResult.Content
			jsonToolMsgID = msg.ID
		}
		if msg.Role == wire.MessageRoleAssistant {
			for _, tc := range msg.ToolCalls {
				wireID := tc.WireID
				if wireID == "" {
					wireID = tc.ID
				}
				switch wireID {
				case "call-04":
					oversizedCallMsgID = msg.ID
				case "call-05":
					afterOversizedCallMsgID = msg.ID
				}
			}
		}
	}
	if canonicalJSONToolPayload == "" || !strings.Contains(canonicalJSONToolPayload, "inventory") || jsonToolMsgID == "" {
		t.Fatalf("missing canonical JSON tool output for call-01: id=%q content=%q", jsonToolMsgID, canonicalJSONToolPayload)
	}
	if oversizedCallMsgID == "" || afterOversizedCallMsgID == "" {
		t.Fatalf("missing canonical message IDs: oversized=%q afterOversized=%q", oversizedCallMsgID, afterOversizedCallMsgID)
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

	// --- Phase 2: Forced compaction — refusal of `pending` array, then controlled 3-array acceptance ---
	qualCompactCfg := limitstest.Budget(t, compaction.DefaultCompactionConfig(), limitstest.Window{
		Tokens: 4096, TriggerPct: 75, HardCeilingPct: 75, TargetPct: 12,
	})
	qualCompactCfg.KeepRecentMessages = 1
	qualCompactCfg.SessionMinSavingsTokens = 1
	qualCompactCfg.SummaryInputTokens = 1400
	qualCompactCfg.SummaryRetryInputTokens = 1000
	qualCompactCfg.SummaryMessageTokens = 650
	qualCompactCfg.ChunkMaxPerPass = 12
	qualCompactCfg.ChunkTokenThreshold = 100_000

	histSvc := h.Sessions.Manager.Runner.History

	// 2a. Controlled reply with a `pending` array is refused and deterministic baseline is published.
	pendingSummarizer := &controlledQualSummarizer{
		revision: "summarizer-pending-refuse",
		replyFn: func(int, string) (string, error) {
			return `{"facts":["Inventory checked."],"completed":["Read README.md"],"pending":["Re-verify payload.json"],"reacquire":[]}`, nil
		},
	}
	pendingCompactor := compaction.NewSimpleCompactor(qualCompactCfg, pendingSummarizer)
	pendingRecallCtx := toolreach.WithRequest(ownerCtx, promptstest.StockToolReach(t, recall.ToolName))
	_, pendingReport, err := pendingCompactor.Compact(pendingRecallCtx, compaction.SessionInfo{
		ID:              sess.ID + "-pending-check",
		RecallAvailable: true,
	}, compaction.ContextMessagesFromAPI(canonicalAfterT1), qualCompactCfg.TargetTokens)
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
		revision: "summarizer-valid-3-array",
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
	// - structural per-row ordered coverage with no duplicate (message_id, part)
	// - each covered row's payload rendered once-only, unescaped (no double-escaping)
	// - zero supplied reasoning summaries leaked into any summariser input
	// - oversized command row split across strictly increasing pages and reconstructed verbatim
	// - rows after oversized command consumed in order after its final part
	summCalls := acceptedSummarizer.Snapshot()
	if len(summCalls) < 2 || len(summCalls) > qualCompactCfg.ChunkMaxPerPass {
		t.Fatalf("summariser calls = %d, want in [2..%d]", len(summCalls), qualCompactCfg.ChunkMaxPerPass)
	}
	seenPartKey := map[string]bool{}
	entriesByMsg := map[string][]qualSummaryEntry{}
	var observedOrderedIDs []string
	prevOrd, prevPart := -1, -1
	for i, call := range summCalls {
		for callID, summary := range thinkingSummaries {
			if strings.Contains(call.Input, summary) {
				t.Fatalf("summariser page %d leaked reasoning summary for %s", i, callID)
			}
		}
		if strings.Contains(call.Input, `\"state\":\"completed\"`) || strings.Contains(call.Input, `\\\"service\\\"`) {
			t.Fatalf("summariser page %d double-escaped JSON tool output", i)
		}
		pageEntries := parseSummaryPageEntries(t, i, call.Input)
		if len(pageEntries) == 0 {
			t.Fatalf("summariser page %d contained zero structural covered entries", i)
		}
		for _, entry := range pageEntries {
			key := fmt.Sprintf("%s#%d", entry.MessageID, entry.Part)
			if seenPartKey[key] {
				t.Fatalf("duplicate summariser entry %s on page %d", key, i)
			}
			seenPartKey[key] = true
			if entry.Ordinal < prevOrd || (entry.Ordinal == prevOrd && entry.Part <= prevPart) {
				t.Fatalf("non-monotonic summariser entry order: prev=(%d,%d) got=(%d,%d) on page %d",
					prevOrd, prevPart, entry.Ordinal, entry.Part, i)
			}
			prevOrd, prevPart = entry.Ordinal, entry.Part
			if len(entriesByMsg[entry.MessageID]) == 0 {
				observedOrderedIDs = append(observedOrderedIDs, entry.MessageID)
			}
			entriesByMsg[entry.MessageID] = append(entriesByMsg[entry.MessageID], entry)
		}
	}

	// Reconcile the ordered covered message IDs against the actual covered canonical rows
	// (no dropped rows after call-05, no out-of-order entries, and every covered row's
	// canonical payload appears verbatim once-only without intra-part duplication).
	expectedCoveredIDs := make([]string, 0, len(viewAccepted.Continuation.Sources))
	for _, src := range viewAccepted.Continuation.Sources {
		canon, ok := canonicalByID[src.MessageID]
		if !ok {
			t.Fatalf("continuation source %s not found in canonical history", src.MessageID)
		}
		if canon.Ord > viewAccepted.Continuation.ThroughOrd {
			t.Fatalf("continuation source %s ord %d exceeds ThroughOrd %d", src.MessageID, canon.Ord, viewAccepted.Continuation.ThroughOrd)
		}
		expectedCoveredIDs = append(expectedCoveredIDs, src.MessageID)
	}
	if !slices.Equal(observedOrderedIDs, expectedCoveredIDs) {
		t.Fatalf("summariser covered message IDs mismatch:\ngot:  %v\nwant: %v", observedOrderedIDs, expectedCoveredIDs)
	}
	for _, msgID := range expectedCoveredIDs {
		parts := entriesByMsg[msgID]
		var joined strings.Builder
		for _, p := range parts {
			joined.WriteString(p.Payload)
		}
		joinedPayload := joined.String()
		canon := canonicalByID[msgID]
		switch {
		case canon.Role == wire.MessageRoleTool && canon.ToolResult != nil && strings.TrimSpace(canon.ToolResult.Content) != "":
			wantContent := strings.TrimSpace(canon.ToolResult.Content)
			if got := strings.Count(joinedPayload, wantContent); got != 1 {
				t.Fatalf("covered tool row %s (ord=%d parts=%d canonLen=%d joinedLen=%d) payload occurrences = %d, want 1",
					msgID, canon.Ord, len(parts), len(wantContent), len(joinedPayload), got)
			}
		case canon.Role == wire.MessageRoleAssistant && len(canon.ToolCalls) > 0:
			for _, tc := range canon.ToolCalls {
				if cmd, ok := tc.Args["command"].(string); ok && cmd != "" {
					if got := strings.Count(joinedPayload, cmd); got != 1 {
						t.Fatalf("covered assistant call row %s command occurrences = %d, want 1", msgID, got)
					}
				}
			}
		case canon.Content != "":
			if got := strings.Count(joinedPayload, canon.Content); got != 1 {
				t.Fatalf("covered row %s content occurrences = %d, want 1", msgID, got)
			}
		}
	}

	// Verify JSON tool result row appears once-only and unescaped.
	jsonEntries := entriesByMsg[jsonToolMsgID]
	if len(jsonEntries) == 0 {
		t.Fatalf("JSON tool result %s missing from summariser pages", jsonToolMsgID)
	}
	var joinedJSON strings.Builder
	for _, e := range jsonEntries {
		joinedJSON.WriteString(e.Payload)
	}
	if got := strings.Count(joinedJSON.String(), canonicalJSONToolPayload); got != 1 {
		t.Fatalf("unescaped JSON output occurrences for %s = %d, want 1", jsonToolMsgID, got)
	}

	// Verify oversized command row splits across strictly distinct, strictly increasing pages
	// and concatenating its parts reconstructs the original fixture command verbatim.
	oversizedParts := entriesByMsg[oversizedCallMsgID]
	if len(oversizedParts) < 2 {
		t.Fatalf("oversized command row %s parts = %d, want >= 2", oversizedCallMsgID, len(oversizedParts))
	}
	var rebuiltOversized strings.Builder
	for idx, p := range oversizedParts {
		if p.Part != idx+1 {
			t.Fatalf("oversized command part %d has part=%d, want %d", idx, p.Part, idx+1)
		}
		if idx > 0 && p.PageIdx < oversizedParts[idx-1].PageIdx {
			t.Fatalf("oversized command parts went backwards in pages: part %d on page %d, part %d on page %d",
				idx, oversizedParts[idx-1].PageIdx, idx+1, p.PageIdx)
		}
		wantMore := idx < len(oversizedParts)-1
		if p.More != wantMore {
			t.Fatalf("oversized command part %d more=%v, want %v", p.Part, p.More, wantMore)
		}
		rebuiltOversized.WriteString(p.Payload)
	}
	if oversizedParts[len(oversizedParts)-1].PageIdx <= oversizedParts[0].PageIdx {
		t.Fatalf("oversized command parts did not span multiple pages: firstPage=%d lastPage=%d parts=%d",
			oversizedParts[0].PageIdx, oversizedParts[len(oversizedParts)-1].PageIdx, len(oversizedParts))
	}
	if got := strings.Count(rebuiltOversized.String(), oversizedProgram); got != 1 {
		t.Fatalf("reconstructed oversized command payload occurrences of original program = %d, want 1", got)
	}

	// Verify row after oversized command appears strictly after its final part in order.
	afterEntries := entriesByMsg[afterOversizedCallMsgID]
	if len(afterEntries) == 0 {
		t.Fatalf("post-oversized call %s missing from summariser pages", afterOversizedCallMsgID)
	}
	lastOversized := oversizedParts[len(oversizedParts)-1]
	firstAfter := afterEntries[0]
	if firstAfter.PageIdx < lastOversized.PageIdx || firstAfter.Ordinal <= lastOversized.Ordinal {
		t.Fatalf("post-oversized row not consumed in order: lastOversized=(page %d ord %d) firstAfter=(page %d ord %d)",
			lastOversized.PageIdx, lastOversized.Ordinal, firstAfter.PageIdx, firstAfter.Ordinal)
	}
	if !strings.Contains(firstAfter.Payload, afterOversized) {
		t.Fatalf("post-oversized entry payload missing %q", afterOversized)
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
	// Restore normal tail retention without expanding the window and reloading the canonical transcript.
	replayCfg := limitstest.Budget(t, compaction.DefaultCompactionConfig(), limitstest.Window{Tokens: qualCompactCfg.ModelContextWindow})
	histSvc.SetCompactor(compaction.NewSimpleCompactor(replayCfg, acceptedSummarizer))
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
	// Verify the first post-compaction wire request separates the exact byte-identical
	// pinned user instruction from the injected continuation record (checking both
	// messages and structured system blocks via structural recall history bounds or
	// supplied newest fact, with no pack-prose assertions).
	newestFact := factTexts[len(factTexts)-1]
	historyCall := fmt.Sprintf(`recall(history={"after_ord":0,"through_ord":%d})`, viewAccepted.Continuation.ThroughOrd)
	firstPostCompactReq := allParsedReqs[13]
	foundPinnedWireUser, foundContinuationWire := false, false
	isContinuationBlock := func(text string) bool {
		if text == userRequest {
			return false
		}
		return strings.Contains(text, historyCall) || strings.Contains(text, newestFact)
	}
	for _, sysText := range extractAnthropicMessageTextBlocks(t, firstPostCompactReq.System) {
		if isContinuationBlock(sysText) {
			foundContinuationWire = true
		}
	}
	for _, msg := range firstPostCompactReq.Messages {
		texts := extractAnthropicMessageTextBlocks(t, msg.Content)
		for _, text := range texts {
			if msg.Role == "user" && text == userRequest {
				foundPinnedWireUser = true
			}
			if isContinuationBlock(text) {
				foundContinuationWire = true
			}
		}
	}
	if !foundPinnedWireUser || !foundContinuationWire {
		var msgRoles []string
		for _, msg := range firstPostCompactReq.Messages {
			msgRoles = append(msgRoles, fmt.Sprintf("%s(%d)", msg.Role, len(msg.Content)))
		}
		t.Fatalf("first post-compaction wire request did not separate pinned user request from continuation data: pinned=%v continuation=%v newestFact=%q sysLen=%d msgs=%v",
			foundPinnedWireUser, foundContinuationWire, newestFact, len(firstPostCompactReq.System), msgRoles)
	}

	// Extend canonical ModelReasoning, signed-byte replay, and briefing purpose checks
	// to Turn 2's tool exchanges (call-12 and call-13) on the compacted path.
	canonicalAfterT2, err := h.Store.Transcript.GetMessages(ownerCtx, sess.ID)
	testutil.FailErr(t, "get canonical messages after turn 2", err)
	turn2ThinkingCallIDs := []string{"call-12", "call-13"}
	verifyCanonicalReasoningAndPurpose(t, ownerCtx, causalReader, sess.ID, turn2ThinkingCallIDs, canonicalAfterT2, thinkingSummaries, storedDetails, hostCallIDs)

	// Verify replayed signed thinking blocks in Turn 2's final request (index 15):
	// every retained Turn 1 block and both Turn 2 blocks (call-12, call-13) match their stored canonical bytes.
	sigToCallID := map[string]string{}
	for callID, sig := range thinkingSignatures {
		sigToCallID[sig] = callID
	}
	replayedTurn2Blocks := extractThinkingBlocksFromRequest(t, allParsedReqs[len(allParsedReqs)-1])
	call12Idx, call13Idx := -1, -1
	for i, rawBlk := range replayedTurn2Blocks {
		var blk qualAnthropicContentBlock
		testutil.FailErr(t, "decode turn 2 replayed thinking block", json.Unmarshal(rawBlk, &blk))
		callID, ok := sigToCallID[blk.Signature]
		if !ok {
			t.Fatalf("turn 2 replayed thinking block %d has unexpected signature %q", i, blk.Signature)
		}
		if !bytes.Equal(rawBlk, storedDetails[callID]) {
			t.Fatalf("turn 2 replayed thinking block %d (%s) byte mismatch:\ngot:  %s\nwant: %s", i, callID, rawBlk, storedDetails[callID])
		}
		if blk.Thinking != thinkingSummaries[callID] {
			t.Fatalf("turn 2 replayed thinking block %s text mismatch", callID)
		}
		if callID == "call-12" {
			call12Idx = i
		}
		if callID == "call-13" {
			call13Idx = i
		}
	}
	if call12Idx < 0 || call13Idx < 0 || call13Idx <= call12Idx {
		t.Fatalf("turn 2 final request missing ordered call-12/call-13 replayed thinking blocks: call12=%d call13=%d total=%d",
			call12Idx, call13Idx, len(replayedTurn2Blocks))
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
		revision: "summarizer-eviction",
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
			if strings.Contains(pageText, src.MessageID) {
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

	reopened := BuildForTestAt(t, storeDir, WithModelFeedFixture())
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

	// Unavailable recovery routes must never be advertised.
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

	// Reconcile every recorded source after SQLite reopen, deriving expectations
	// from canonicalAfterT1 (fail-closed on any unknown handle, missing command,
	// or mismatched stored body).
	type canonicalHandleExpectation struct {
		Command string
		Stdout  string
		State   string
		Status  *int
	}
	cmdByHostCallID := map[string]string{}
	for _, msg := range canonicalAfterT1 {
		if msg.Role == wire.MessageRoleAssistant {
			for _, tc := range msg.ToolCalls {
				if cmd, ok := tc.Args["command"].(string); ok && cmd != "" {
					cmdByHostCallID[tc.ID] = cmd
				}
			}
		}
	}
	canonicalHandleByHandle := map[string]canonicalHandleExpectation{}
	for _, msg := range canonicalAfterT1 {
		if msg.Role != wire.MessageRoleTool || msg.ToolResult == nil || len(msg.EvidenceHandles) == 0 {
			continue
		}
		var env struct {
			State  string `json:"state"`
			Status *int   `json:"status"`
			Stdout string `json:"stdout"`
		}
		rawEnvelope := msg.ToolResult.Content
		if idx := strings.IndexByte(rawEnvelope, '{'); idx > 0 {
			rawEnvelope = rawEnvelope[idx:]
		}
		testutil.FailErr(t, "unmarshal canonical command envelope "+msg.ID, json.Unmarshal([]byte(rawEnvelope), &env))
		exp := canonicalHandleExpectation{
			Command: cmdByHostCallID[msg.ToolResult.ToolCallID],
			Stdout:  strings.TrimRight(env.Stdout, "\n"),
			State:   env.State,
			Status:  env.Status,
		}
		for _, handle := range msg.EvidenceHandles {
			canonicalHandleByHandle[handle] = exp
		}
	}
	catFileRE := regexp.MustCompile(`\bcat\s+(\S+)`)

	// Every recorded source is recoverable through the recall address the
	// record advertises for it: a handle query, or a history record by message.
	advertisedRecalls := map[string]bool{}
	for _, call := range parseAllQualRecallCalls(t, renderedRecord) {
		address, err := json.Marshal(call)
		testutil.FailErr(t, "encode advertised recall address", err)
		advertisedRecalls[string(address)] = true
	}
	recordedSources := 0
	fullHandleChecks := 0
	checkedPayloadJSON := false
	checkedBoundedLong := false
	for _, src := range reopenedView.Continuation.Sources {
		recordedSources++
		cmdName := src.Command
		if cmdName != "" {
			exec := src.Execution
			if exec == nil || ((exec.ExitCode == nil || *exec.ExitCode != 0) && exec.SourceVerdict != "passed") {
				t.Fatalf("recorded command source %s has no successful recorded outcome: %+v", src.MessageID, exec)
			}
		}
		var calls []map[string]any
		for _, handle := range src.Handles {
			calls = append(calls, map[string]any{"query": "handle:" + handle})
		}
		if len(src.Handles) == 0 {
			calls = append(calls, map[string]any{"history": map[string]any{
				"through_ord": float64(reopenedView.Continuation.ThroughOrd), "message_id": src.MessageID, "format": "record",
			}})
		}
		for _, callArgs := range calls {
			address, err := json.Marshal(callArgs)
			testutil.FailErr(t, "encode recall address", err)
			if !advertisedRecalls[string(address)] {
				t.Fatalf("detailed continuation does not advertise recall %s for source %s:\n%s", address, src.MessageID, renderedRecord)
			}
			rawRecall, err := reopened.ToolRegistry.Run(recallCtx, recall.ToolName, callArgs, recallToolCtx)
			testutil.FailErr(t, "run advertised recall call", err)
			var res recall.Result
			testutil.FailErr(t, "decode advertised recall result", json.Unmarshal([]byte(rawRecall), &res))
			if res.Resolution != recall.ResolutionMatched {
				t.Fatalf("advertised recall call %+v failed resolution: %+v", callArgs, res)
			}
			if q, ok := callArgs["query"].(string); ok {
				if cmdName == "" {
					t.Fatalf("recorded handle source %s has no recorded command", src.MessageID)
				}
				handle := strings.TrimPrefix(q, "handle:")
				exp, found := canonicalHandleByHandle[handle]
				if !found {
					t.Fatalf("recorded handle %q not found in canonical history (source %s)", handle, src.MessageID)
				}
				if exp.State != "completed" || exp.Status == nil || *exp.Status != 0 {
					t.Fatalf("canonical command envelope for %q unexpected state=%q status=%v", handle, exp.State, exp.Status)
				}
				bodyHit := findBodyHit(res)
				if len(res.Hits) == 0 || bodyHit == nil {
					t.Fatalf("advertised handle recall %q returned no body hit: %+v", q, res)
				}
				if cmdName == "cat long-output.txt" && strings.HasPrefix(handle, "read#") {
					checkedBoundedLong = true
					wantPrefix := strings.Split(exp.Stdout, "\n")[:recall.BodyMaxLines]
					if !bodyHit.BodyTruncated || len(bodyHit.Body) != recall.BodyMaxLines {
						t.Fatalf("long-output.txt bounded evidence mismatch: truncated=%v len=%d want=%d",
							bodyHit.BodyTruncated, len(bodyHit.Body), recall.BodyMaxLines)
					}
					if !slices.Equal(bodyHit.Body, wantPrefix) {
						t.Fatalf("long-output.txt bounded prefix mismatch against canonical stdout")
					}
					if bodyHit.Record == nil || bodyHit.Record.Format != "record" {
						t.Fatalf("long-output.txt bounded evidence missing canonical record request: %+v", bodyHit.Record)
					}
					continue
				}
				if bodyHit.BodyTruncated {
					t.Fatalf("full handle %q (%q) unexpectedly truncated", q, cmdName)
				}
				gotBody := strings.Join(bodyHit.Body, "\n")
				switch {
				case strings.HasPrefix(handle, "read#"):
					fm := catFileRE.FindStringSubmatch(exp.Command)
					if len(fm) != 2 {
						t.Fatalf("read handle %q canonical command %q has no cat file target", handle, exp.Command)
					}
					rawFile, readErr := os.ReadFile(filepath.Join(workspace, fm[1]))
					testutil.FailErr(t, "read canonical fixture file "+fm[1], readErr)
					wantFile := strings.TrimRight(string(rawFile), "\n")
					if gotBody != wantFile {
						t.Fatalf("recalled read handle %q (%s) body mismatch:\ngot:  %q\nwant: %q", handle, fm[1], gotBody, wantFile)
					}
				case strings.HasPrefix(handle, "command#"):
					if exp.Stdout == "" {
						t.Fatalf("command handle %q canonical stdout is empty", handle)
					}
					idx := strings.IndexByte(gotBody, '{')
					if idx < 0 {
						t.Fatalf("recalled command handle %q (%q) missing JSON envelope:\ngot: %q", handle, cmdName, gotBody)
					}
					var recalledEnv struct {
						State  string `json:"state"`
						Status *int   `json:"status"`
						Stdout string `json:"stdout"`
					}
					testutil.FailErr(t, "unmarshal recalled command envelope "+handle, json.Unmarshal([]byte(gotBody[idx:]), &recalledEnv))
					if recalledEnv.State != exp.State || recalledEnv.Status == nil || *recalledEnv.Status != *exp.Status || strings.TrimRight(recalledEnv.Stdout, "\n") != exp.Stdout {
						t.Fatalf("recalled command handle %q (%q) envelope mismatch: got state=%q status=%v stdout=%q, want state=%q status=%d stdout=%q",
							handle, cmdName, recalledEnv.State, recalledEnv.Status, strings.TrimRight(recalledEnv.Stdout, "\n"), exp.State, *exp.Status, exp.Stdout)
					}
				default:
					t.Fatalf("unsupported recorded handle prefix %q (source %s)", handle, src.MessageID)
				}
				if cmdName == "cat payload.json" {
					checkedPayloadJSON = true
				}
				fullHandleChecks++
			} else if _, ok := callArgs["history"]; ok {
				if res.History == nil || res.History.Format != "record" || len(res.History.Entries) != 1 {
					t.Fatalf("advertised history recall %+v mismatch: %+v", callArgs, res)
				}
				if res.History.Entries[0].MessageID != src.MessageID {
					t.Fatalf("recalled history entry MessageID = %q, want %q", res.History.Entries[0].MessageID, src.MessageID)
				}
				if _, ok := canonicalByID[src.MessageID]; !ok {
					t.Fatalf("recalled history entry %q not found in canonical history", src.MessageID)
				}
			}
		}
	}
	if recordedSources < 4 || fullHandleChecks < 3 || !checkedPayloadJSON || !checkedBoundedLong {
		t.Fatalf("incomplete reopened source reconciliation: sources=%d fullChecks=%d payloadJSON=%v boundedLong=%v",
			recordedSources, fullHandleChecks, checkedPayloadJSON, checkedBoundedLong)
	}

	// The reopened eviction record renders at compact level with its newest
	// facts and at most four recovery sources, each handle advertised once.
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
	// Advertised sources are identified by the recorded handles their recall
	// addresses name; descriptions by the recorded command each source carries.
	sourceByHandle := map[string]messageview.ContinuationSource{}
	for _, src := range compactRec.Sources {
		for _, handle := range src.Handles {
			sourceByHandle[handle] = src
		}
	}
	advertisedSources := func(label, rendered string) []messageview.ContinuationSource {
		t.Helper()
		seenHandles := map[string]bool{}
		seenSources := map[string]bool{}
		var out []messageview.ContinuationSource
		for _, call := range parseAllQualRecallCalls(t, rendered) {
			q, ok := call["query"].(string)
			if !ok {
				continue
			}
			handle := strings.TrimPrefix(q, "handle:")
			src, known := sourceByHandle[handle]
			if !known {
				t.Fatalf("%s continuation advertised unrecorded handle %q:\n%s", label, handle, rendered)
			}
			if seenHandles[handle] {
				t.Fatalf("%s continuation duplicated handle %q:\n%s", label, handle, rendered)
			}
			seenHandles[handle] = true
			if !seenSources[src.MessageID] {
				seenSources[src.MessageID] = true
				out = append(out, src)
			}
		}
		return out
	}
	compactSources := advertisedSources("compact", compactRendered)
	if len(compactSources) == 0 || len(compactSources) > 4 {
		t.Fatalf("compact continuation advertised %d sources, want 1..4:\n%s", len(compactSources), compactRendered)
	}
	// One token short of the compact record forces description drops while the
	// compact level still fits: oldest descriptions drop before any source does.
	tightTokens := tokenest.FromUnitCount(len(compactRendered), tokenest.DefaultDivisor) - 1
	tightRec := compactRec
	tightRendered, err := compaction.RenderContinuation(recallCtx, &tightRec, true, tightTokens)
	testutil.FailErr(t, "render tight compact continuation", err)
	if gotTokens := tokenest.FromUnitCount(len(tightRendered), tokenest.DefaultDivisor); gotTokens > tightTokens {
		t.Fatalf("tight continuation tokens = %d, exceeds explicit budget %d", gotTokens, tightTokens)
	}
	if tightRec.Level != "compact" {
		t.Fatalf("tight continuation level = %q, want compact", tightRec.Level)
	}
	tightSources := advertisedSources("tight", tightRendered)
	sourceIDs := func(sources []messageview.ContinuationSource) []string {
		ids := make([]string, len(sources))
		for i, src := range sources {
			ids[i] = src.MessageID
		}
		slices.Sort(ids)
		return ids
	}
	if !slices.Equal(sourceIDs(tightSources), sourceIDs(compactSources)) {
		t.Fatalf("tight compact changed advertised sources (%v -> %v) instead of dropping oldest descriptions first", sourceIDs(compactSources), sourceIDs(tightSources))
	}
	slices.SortFunc(tightSources, func(a, b messageview.ContinuationSource) int { return cmp.Compare(a.Ord, b.Ord) })
	described, dropped := false, 0
	for _, src := range tightSources {
		if src.Command == "" {
			continue
		}
		hasDescription := strings.Contains(tightRendered, strconv.Quote(src.Command))
		if described && !hasDescription {
			t.Fatalf("tight compact dropped the description of source %s (ord %d) while keeping an older one:\n%s", src.MessageID, src.Ord, tightRendered)
		}
		if !hasDescription {
			dropped++
		}
		described = described || hasDescription
	}
	if dropped == 0 {
		t.Fatalf("tight compact dropped no description under a budget below the compact record:\n%s", tightRendered)
	}

	// --- Phase 6: Stored view in previous ContinuationFormat is rebuilt once on reopen ---
	staleView := *reopenedView
	staleCont := *reopenedView.Continuation
	staleCont.Format = messageview.ContinuationFormat - 1
	staleView.Continuation = &staleCont
	staleView.Generation = reopenedView.Generation + 1
	testutil.FailErr(t, "seed previous ContinuationFormat view", reopened.Store.Compaction.PutCompactionView(reopenCtx, sess.ID, staleView))
	testutil.FailErr(t, "close reopened host before format rebuild", reopened.Close())

	reopenFmt1 := BuildForTestAt(t, storeDir, WithModelFeedFixture())
	reopenFmt1.Start(t)
	reopenFmt1Ctx := reopenFmt1.OwnerCtx(t, ctx)
	if _, ok, err := reopenFmt1.Store.Compaction.GetCompactionView(reopenFmt1Ctx, sess.ID); err != nil || ok {
		t.Fatalf("previous ContinuationFormat view was not rejected on reopen: ok=%v err=%v", ok, err)
	}
	rebuildSummarizer := &controlledQualSummarizer{
		revision: "summarizer-format-rebuild",
		replyFn: func(int, string) (string, error) {
			return `{"facts":["Rebuilt continuation in current format."],"completed":[],"reacquire":[]}`, nil
		},
	}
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

	reopenFmt2 := BuildForTestAt(t, storeDir, WithModelFeedFixture())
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

	// --- Phase 8: Debug capture satisfies the body-reference invariant ---
	observability.CloseLLMDebug()
	captureRows, captureRefs, captureFullBodies := assertCaptureBodyReferenceInvariant(t, capturePath)
	if captureRows < 16 || captureFullBodies == 0 || captureRefs == 0 {
		t.Fatalf("unexpected debug capture counts: rows=%d fullBodies=%d refs=%d", captureRows, captureFullBodies, captureRefs)
	}

	t.Logf("CONTINUATION_QUALIFICATION_COUNTS provider_calls=%d summariser_calls=%d rebuild_calls=%d published_gen=%d capture_rows=%d capture_full=%d capture_refs=%d",
		anthropicSrv.RequestCount(), len(summCalls), rebuildCalls, rebuiltGen, captureRows, captureFullBodies, captureRefs)
}
