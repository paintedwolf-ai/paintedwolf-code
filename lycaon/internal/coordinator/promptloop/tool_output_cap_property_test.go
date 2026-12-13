package promptloop

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/datamark"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/zstdcodec"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	capPropertyResultBytes = 4 << 10
	capPropertySpillBytes  = 64 << 10
)

// truncationCodes are the receipts a fitted result may carry.
var truncationCodes = []string{"TOOL_OUTPUT_TRUNCATED", "TOOL_OUTPUT_SPILL_CAPPED", "TOOL_SURVEY_BYTE_CLAMPED", "OVERLAY_PROMOTE_SPILL"}

// refusalCodes are the typed refusals a result past its limits may earn.
var refusalCodes = []string{tooloutput.ToolResultTooLargeCode, tooloutput.ToolOutputSpillCapExceededCode, tooloutput.ToolOutputSpillUnavailableCode}

// TestEveryCatalogToolResultIsFittedToItsCap drives every catalog tool's
// result, under, at and over the session's result cap and past its spill
// cap, through the gate between a tool and the model. Each result arrives
// whole, or cut to the cap with a receipt and spilled in full, or refused
// with a typed code; none reaches the model past its cap unannounced.
func TestEveryCatalogToolResultIsFittedToItsCap(t *testing.T) {
	ids, err := toolstest.ParseCatalogToolIDs()
	testutil.FailErr(t, "read the tool catalog", err)
	if len(ids) == 0 {
		t.Fatal("the tool catalog names no tools")
	}
	dataDir := t.TempDir()
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{Limits: func(context.Context, *api.Session) settings.SessionLimits {
			return settings.SessionLimits{MaxToolResultBytes: capPropertyResultBytes, MaxToolSpillBytes: capPropertySpillBytes}
		}},
		Closeout: CloseoutDeps{HintConfig: loadCoordinatorTestHintConfig(t)},
		Tools:    ToolsDeps{DataDir: dataDir},
	})
	sess := &api.Session{ID: "cap-session", ProjectID: "cap-project"}
	hostDir := project.HostDataDir(dataDir, sess.ProjectID)
	sizes := map[string]int{
		"under": capPropertyResultBytes - 1, "at": capPropertyResultBytes,
		"over": capPropertyResultBytes + 1, "past spill": capPropertySpillBytes + 1,
	}
	for _, tool := range ids {
		for name, size := range sizes {
			content := capPropertyOutput(size)
			got := loop.Batch.fitToolOutput(t.Context(), sess, tool, map[string]any{}, content, true, toolOutputFraming{})
			if problem := capPropertyViolation(tool, content, got, hostDir); problem != "" {
				t.Errorf("%s, %s its cap (%d bytes): %s", tool, name, size, problem)
			}
		}
	}
}

// capPropertyViolation names how got breaks the cap contract for content.
func capPropertyViolation(tool, content string, got toolResultProjection, hostDir string) string {
	if got.reject != nil {
		if !slices.Contains(refusalCodes, got.reject.Code) {
			return "refused with untyped code " + got.reject.Code
		}
		if len(content) <= capPropertyResultBytes {
			return "refused a result within its cap: " + got.reject.Code
		}
		return ""
	}
	limit := capPropertyResultBytes
	if tooloutput.IsOverlayPromoteTool(tool) {
		limit = tooloutput.OverlayToolResultMaxBytes(capPropertyResultBytes)
	}
	code := ""
	for _, candidate := range truncationCodes {
		if got.facts.HasCode(candidate) {
			code = candidate
		}
	}
	switch {
	case code == "" && got.content != content:
		return "changed a result without a receipt"
	case code == "" && len(content) > limit:
		return "delivered past the cap without a receipt"
	case code != "" && len(got.content) > limit:
		return code + " delivered " + strconv.Itoa(len(got.content)) + " bytes past the cap (including truncation notice)"
	case code == "TOOL_OUTPUT_TRUNCATED" && !spillHolds(hostDir, content):
		return "truncated without spilling the whole result; spill files: " + spillFiles(hostDir)
	}
	return ""
}

// capPropertyOutput is size bytes of line-addressable text.
func capPropertyOutput(size int) string {
	line := strings.Repeat("x", 63) + "\n"
	out := strings.Repeat(line, size/len(line)+1)
	return out[:size]
}

// spillFiles lists the files under hostDir with their sizes.
func spillFiles(hostDir string) string {
	var out []string
	_ = filepath.WalkDir(hostDir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if info, statErr := d.Info(); statErr == nil {
				rel, _ := filepath.Rel(hostDir, path)
				out = append(out, rel+"="+strconv.FormatInt(info.Size(), 10))
			}
		}
		return nil
	})
	return strings.Join(out, ", ")
}

// spillHolds reports whether a spill file under hostDir holds content whole,
// as written or in the line-addressable rendering the spill prefers.
func spillHolds(hostDir, content string) bool {
	rendered := tooloutput.LineAddressableToolJSON(content)
	found := false
	_ = filepath.WalkDir(hostDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || found {
			return nil
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return nil
		}
		// Spills are stored compressed.
		data, decodeErr := zstdcodec.Decompress(raw)
		found = decodeErr == nil && (string(data) == content || string(data) == rendered)
		return nil
	})
	return found
}

// TestFitToolOutputProvenanceFramingBoundaries verifies that externally-authored
// tool outputs strictly fit within maxBytes after datamark.Frame wrapping across
// below/at/above framing overhead boundaries, both trailing-newline cases, and
// pre-framed payloads whose original closing delimiter would be truncated.
func TestFitToolOutputProvenanceFramingBoundaries(t *testing.T) {
	const frameSource = "command"
	overhead := len(datamark.Frame(frameSource, "x", time.Now().UTC())) - 1

	assertValidClosedFrame := func(t *testing.T, framed string) {
		t.Helper()
		if !datamark.Framed(framed) {
			t.Fatalf("expected valid opening datamark frame, got %q", framed)
		}
		openEnd := strings.Index(framed, "⟫\n")
		if openEnd < 0 || !strings.HasPrefix(framed, "⟪external:") {
			t.Fatalf("malformed opening datamark delimiter: %q", framed)
		}
		nonce := framed[len("⟪external:"):openEnd]
		closing := "\n⟪/external:" + nonce + "⟫"
		if !strings.HasSuffix(framed, closing) {
			t.Fatalf("missing matching closing datamark delimiter %q in %q", closing, framed)
		}
	}

	buildLoop := func(t *testing.T, maxBytes int) (*PromptLoop, string) {
		t.Helper()
		dataDir := t.TempDir()
		loop := NewPromptLoopForTest(PromptLoopDeps{
			Context: ContextDeps{Limits: func(context.Context, *api.Session) settings.SessionLimits {
				return settings.SessionLimits{MaxToolResultBytes: maxBytes, MaxToolSpillBytes: capPropertySpillBytes}
			}},
			Closeout: CloseoutDeps{HintConfig: loadCoordinatorTestHintConfig(t)},
			Tools:    ToolsDeps{DataDir: dataDir},
		})
		return loop, dataDir
	}

	sess := &api.Session{ID: "frame-sess", ProjectID: "frame-proj"}

	// 1. Below and equal to framing overhead must fail closed (never drop
	//    provenance or treat zero remainder as unlimited).
	for _, tc := range []struct {
		name   string
		maxCap int
	}{
		{"below_overhead", overhead - 1},
		{"equal_overhead", overhead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loop, _ := buildLoop(t, tc.maxCap)
			got := loop.Batch.fitToolOutput(t.Context(), sess, "command", map[string]any{}, "payload", true, toolOutputFraming{frameSource: frameSource})
			if got.reject == nil || got.reject.Code != tooloutput.ToolResultTooLargeCode {
				t.Fatalf("cap=%d (overhead=%d): expected %s rejection, got content=%q reject=%+v",
					tc.maxCap, overhead, tooloutput.ToolResultTooLargeCode, got.content, got.reject)
			}
		})
	}

	// 2. Just above and well above framing overhead, both with and without
	//    trailing newline: final composed message must be valid UTF-8, carry a
	//    closed datamark frame, fit strictly within maxBytes, and preserve spill.
	for _, delta := range []int{1, 16, 128, 512} {
		for _, trailingNL := range []bool{false, true} {
			name := "above_overhead_" + strconv.Itoa(delta)
			if trailingNL {
				name += "_with_nl"
			} else {
				name += "_no_nl"
			}
			t.Run(name, func(t *testing.T) {
				maxCap := overhead + delta
				loop, dataDir := buildLoop(t, maxCap)
				raw := strings.Repeat("alpha-beta-gamma-狼", 120)
				if trailingNL {
					raw += "\n"
				}
				got := loop.Batch.fitToolOutput(t.Context(), sess, "command", map[string]any{}, raw, true, toolOutputFraming{frameSource: frameSource})
				if got.reject != nil {
					t.Fatalf("unexpected reject at cap=%d: %+v", maxCap, got.reject)
				}
				run := toolInvocation{content: got.content, facts: got.facts}
				msg := loop.Tools.composeToolResultMessage(t.Context(), sess, sess.ID, api.ToolCall{ID: "tc-1", Name: "command"}, "asst-1", api.MessageOriginTool, &run)
				if !utf8.ValidString(msg.Content) {
					t.Fatalf("emitted framed content is invalid UTF-8")
				}
				if len(msg.Content) > maxCap {
					t.Fatalf("emitted framed content len=%d exceeds cap=%d (overhead=%d)", len(msg.Content), maxCap, overhead)
				}
				assertValidClosedFrame(t, msg.Content)
				if !spillHolds(project.HostDataDir(dataDir, sess.ProjectID), raw) {
					t.Fatalf("full raw payload was not preserved in spill artifact")
				}
			})
		}
	}

	// 3. Pre-framed payload whose original closing delimiter would be severed by
	//    truncation must unwrap, spill the inner payload, fit within maxBytes,
	//    and emit a fresh validly closed datamark frame.
	t.Run("preframed_payload_exceeding_cap_reframed_cleanly", func(t *testing.T) {
		maxCap := overhead + 256
		loop, dataDir := buildLoop(t, maxCap)
		inner := strings.Repeat("preframed-body-line\n", 80)
		preframed := datamark.Frame(frameSource, inner, time.Now().UTC())
		if len(preframed) <= maxCap {
			t.Fatalf("fixture sanity: preframed len=%d must exceed cap=%d", len(preframed), maxCap)
		}
		got := loop.Batch.fitToolOutput(t.Context(), sess, "command", map[string]any{}, preframed, true, toolOutputFraming{frameSource: frameSource})
		if got.reject != nil {
			t.Fatalf("unexpected reject for preframed payload: %+v", got.reject)
		}
		run := toolInvocation{content: got.content, facts: got.facts}
		msg := loop.Tools.composeToolResultMessage(t.Context(), sess, sess.ID, api.ToolCall{ID: "tc-2", Name: "command"}, "asst-2", api.MessageOriginTool, &run)
		if len(msg.Content) > maxCap {
			t.Fatalf("reframed emitted content len=%d exceeds cap=%d", len(msg.Content), maxCap)
		}
		assertValidClosedFrame(t, msg.Content)
		if !spillHolds(project.HostDataDir(dataDir, sess.ProjectID), inner) {
			t.Fatalf("unwrapped inner payload was not preserved in spill artifact")
		}
	})

	// 4. Unclosed frame prefix must NOT be dropped by unwrapDatamarkFrame, and
	//    a well-formed frame with a trailing newline preserves that newline.
	t.Run("unwrap_datamark_frame_boundaries", func(t *testing.T) {
		unclosed := "⟪external:deadbeef⟫\nsource: command · retrieved 2026-12-13T00:00:00Z\n" +
			datamark.UntrustedTeaching + "\n\npartial body without close"
		if got, ok := unwrapDatamarkFrame(unclosed); ok || got != unclosed {
			t.Fatalf("unclosed frame must not drop prefix: ok=%v got=%q", ok, got)
		}
		withNL := "line1\nline2\n"
		framed := datamark.Frame(frameSource, withNL, time.Now().UTC())
		got, ok := unwrapDatamarkFrame(framed)
		if !ok || got != withNL {
			t.Fatalf("well-formed frame with trailing newline: ok=%v got=%q want=%q", ok, got, withNL)
		}
	})

	// 5. Committed wire cap enforcement with prepended handle tags:
	//    (a) near-cap structured JSON fits cleanly without corrupting JSON, and
	//    (b) impossible-to-fit cap fails closed with TOOL_RESULT_TOO_LARGE.
	t.Run("committed_wire_cap_with_handles_and_impossible_cap", func(t *testing.T) {
		handle := "ev:00000000-0000-0000-0000-000000000001"
		jsonBody := `{"stdout":"UTF8_SENTINEL ` + strings.Repeat("abc", 120) + `","status":0}`
		tagged := guidance.PrependHandleTag(jsonBody, handle) + "\n\nSpilled to `tool-output/x.txt`\nCode: TOOL_OUTPUT_TRUNCATED"

		// (a) Near-cap: fits within 512 bytes preserving handle, sentinel, and valid JSON.
		loopFit, _ := buildLoop(t, 512)
		msgFit := api.Message{
			ID:              "m-fit",
			Role:            api.MessageRoleTool,
			Origin:          api.MessageOriginTool,
			Authority:       api.ContentAuthorityNone,
			TrustTier:       api.ContentTrustTierUntrusted,
			Content:         tagged,
			EvidenceHandles: []string{handle},
			ToolResult: &api.ToolResult{
				Tool:       "command",
				ToolCallID: "tc-fit",
				Content:    tagged,
				Outcome:    api.ToolResultOutcomeCompleted,
			},
		}
		loopFit.Batch.enforceCommittedToolWireCap(t.Context(), sess, "command", &msgFit)
		if gotBytes := toolWireProjectionBytes(msgFit); gotBytes > 512 {
			t.Fatalf("near-cap projected wire bytes = %d exceeds 512", gotBytes)
		}
		if !strings.Contains(msgFit.Content, "UTF8_SENTINEL") || !strings.Contains(msgFit.Content, "Code: TOOL_OUTPUT_TRUNCATED") {
			t.Fatalf("near-cap fit lost sentinel or truncation code: %q", msgFit.Content)
		}

		// (b) Impossible cap: fails closed with explicit TOOL_RESULT_TOO_LARGE refusal.
		loopTiny, _ := buildLoop(t, 48)
		msgTiny := api.Message{
			ID:              "m-tiny",
			Role:            api.MessageRoleTool,
			Origin:          api.MessageOriginTool,
			Authority:       api.ContentAuthorityNone,
			TrustTier:       api.ContentTrustTierUntrusted,
			Content:         tagged,
			EvidenceHandles: []string{handle},
			ToolResult: &api.ToolResult{
				Tool:       "command",
				ToolCallID: "tc-tiny",
				Content:    tagged,
				Outcome:    api.ToolResultOutcomeCompleted,
			},
		}
		loopTiny.Batch.enforceCommittedToolWireCap(t.Context(), sess, "command", &msgTiny)
		if msgTiny.ToolResult.Outcome != api.ToolResultOutcomeRejected {
			t.Fatalf("impossible cap expected rejected outcome, got %q", msgTiny.ToolResult.Outcome)
		}
		if !slices.Contains(msgTiny.ToolResult.Codes, tooloutput.ToolResultTooLargeCode) {
			t.Fatalf("impossible cap missing %s code: %v", tooloutput.ToolResultTooLargeCode, msgTiny.ToolResult.Codes)
		}
	})
}
