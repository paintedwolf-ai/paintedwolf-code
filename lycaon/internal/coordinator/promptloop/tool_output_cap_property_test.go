package promptloop

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/datamark"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/zstdcodec"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	capPropertyResultBytes = 4 << 10
	capPropertySpillBytes  = 64 << 10
)

// truncationCodes are the receipts a fitted result may carry.
var truncationCodes = []policycode.Code{policycode.ToolOutputTruncated, policycode.ToolOutputSpillCapped, policycode.ToolSurveyByteClamped, policycode.OverlayPromoteSpill}

// refusalCodes are the typed refusals a result past its limits may earn.
var refusalCodes = []policycode.Code{policycode.ToolResultTooLarge, policycode.ToolOutputSpillCapExceeded, policycode.ToolOutputSpillUnavailable}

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
		Context: ContextDeps{Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
			return settings.SessionLimits{MaxToolResultBytes: capPropertyResultBytes, MaxToolSpillBytes: capPropertySpillBytes}, nil
		}},
		Closeout: CloseoutDeps{HintConfig: loadCoordinatorTestHintConfig(t)},
		Tools:    ToolsDeps{PolicyCode: stockPolicyCode, DataDir: dataDir},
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
			got := loop.Batch.fitToolOutput(t.Context(), sess, tool, map[string]any{}, content, true, toolOutputFraming{}, settings.SessionLimits{MaxToolResultBytes: capPropertyResultBytes, MaxToolSpillBytes: capPropertySpillBytes})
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
			return "refused with untyped code " + got.reject.Code.String()
		}
		if len(content) <= capPropertyResultBytes {
			return "refused a result within its cap: " + got.reject.Code.String()
		}
		return ""
	}
	limit := capPropertyResultBytes
	if tooloutput.IsOverlayPromoteTool(tool) {
		limit = tooloutput.OverlayToolResultMaxBytes(capPropertyResultBytes)
	}
	code := policycode.Code{}
	for _, candidate := range truncationCodes {
		if got.facts.HasCode(candidate) {
			code = candidate
		}
	}
	switch {
	case code.IsZero() && got.content != content:
		return "changed a result without a receipt"
	case code.IsZero() && len(content) > limit:
		return "delivered past the cap without a receipt"
	case !code.IsZero() && (len(got.content)+len(got.facts.HostNote)) > limit:
		return code.String() + " delivered " + strconv.Itoa((len(got.content) + len(got.facts.HostNote))) + " bytes past the cap (including truncation notice)"
	case code == policycode.ToolOutputTruncated && !spillHolds(hostDir, got.content+got.facts.HostNote, content):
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

// spillHolds reports whether a spill file named in resultContent under hostDir
// holds content whole, as written or in the line-addressable rendering the spill prefers.
func spillArtifactOnDiskHolds(hostDir, content string) bool {
	rendered := tooloutput.LineAddressableToolJSON(content)
	matches, err := filepath.Glob(filepath.Join(hostDir, "tool-output", "*.txt"))
	if err != nil {
		return false
	}
	for _, diskPath := range matches {
		raw, readErr := os.ReadFile(diskPath)
		if readErr != nil {
			continue
		}
		data, decodeErr := zstdcodec.Decompress(raw)
		if decodeErr == nil && (string(data) == content || string(data) == rendered) {
			return true
		}
	}
	return false
}

func spillHolds(hostDir, resultContent, content string) bool {
	rendered := tooloutput.LineAddressableToolJSON(content)
	paths := tooloutput.SpillPaths(resultContent)
	if len(paths) == 0 {
		return false
	}
	for _, rel := range paths {
		raw, readErr := os.ReadFile(tooloutput.DiskPath(hostDir, rel))
		if readErr != nil {
			continue
		}
		// Spills are stored compressed.
		data, decodeErr := zstdcodec.Decompress(raw)
		if decodeErr == nil && (string(data) == content || string(data) == rendered) {
			return true
		}
	}
	return false
}

func assertValidClosedDatamarkFrame(t *testing.T, framed string) {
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

func newFramingBoundaryPromptLoop(t *testing.T, maxBytes int) (*PromptLoop, string) {
	t.Helper()
	dataDir := t.TempDir()
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
			return settings.SessionLimits{MaxToolResultBytes: maxBytes, MaxToolSpillBytes: capPropertySpillBytes}, nil
		}},
		Closeout: CloseoutDeps{HintConfig: loadCoordinatorTestHintConfig(t)},
		Tools:    ToolsDeps{PolicyCode: stockPolicyCode, DataDir: dataDir},
	})
	return loop, dataDir
}

// TestFitToolOutputProvenanceFramingBoundaries verifies datamark framing
// below/at/above framing overhead boundaries, both trailing-newline cases, and
// pre-framed payloads whose original closing delimiter would be truncated.
func TestFitToolOutputProvenanceFramingBoundaries(t *testing.T) {
	const frameSource = "command"
	overhead := len(datamark.Frame(frameSource, "x", time.Now().UTC())) - 1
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
			loop, _ := newFramingBoundaryPromptLoop(t, tc.maxCap)
			got := loop.Batch.fitToolOutput(t.Context(), sess, "command", map[string]any{}, "payload", true, toolOutputFraming{frameSource: frameSource}, settings.SessionLimits{MaxToolResultBytes: tc.maxCap, MaxToolSpillBytes: capPropertySpillBytes})
			if got.reject == nil || got.reject.Code != policycode.ToolResultTooLarge {
				t.Fatalf("cap=%d (overhead=%d): expected %s rejection, got content=%q reject=%+v",
					tc.maxCap, overhead, policycode.ToolResultTooLarge, got.content, got.reject)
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
				loop, dataDir := newFramingBoundaryPromptLoop(t, maxCap)
				raw := strings.Repeat("alpha-beta-gamma-狼", 120)
				if trailingNL {
					raw += "\n"
				}
				got := loop.Batch.fitToolOutput(t.Context(), sess, "command", map[string]any{}, raw, true, toolOutputFraming{frameSource: frameSource}, settings.SessionLimits{MaxToolResultBytes: maxCap, MaxToolSpillBytes: capPropertySpillBytes})
				if !spillArtifactOnDiskHolds(project.HostDataDir(dataDir, sess.ProjectID), raw) {
					t.Fatal("raw result not preserved in spill")
				}
				if delta <= 128 {
					if got.reject == nil || got.reject.Code != policycode.ToolResultTooLarge {
						t.Fatal("accepted a result without room for its complete spill notice")
					}
					return
				}
				if got.reject != nil {
					t.Fatalf("unexpected reject at cap=%d: %+v", maxCap, got.reject)
				}
				run := toolInvocation{content: got.content, facts: got.facts}
				msg := loop.Tools.composeToolResultMessage(t.Context(), sess, sess.ID, api.ToolCall{ID: "tc-1", Name: "command"}, "asst-1", api.MessageOriginRetrieval, &run)
				run.presentation(msg.Origin, "command").frame(&msg)
				if !utf8.ValidString(msg.Content) {
					t.Fatalf("emitted framed content is invalid UTF-8")
				}
				if len(msg.Content)+len(run.facts.HostNote) > maxCap {
					t.Fatalf("emitted framed content len=%d exceeds cap=%d (overhead=%d)", len(msg.Content), maxCap, overhead)
				}
				assertValidClosedDatamarkFrame(t, msg.Content)
				hostDir := project.HostDataDir(dataDir, sess.ProjectID)
				if delta >= 512 {
					if !spillHolds(hostDir, msg.Content+run.facts.HostNote, raw) {
						t.Fatalf("full raw payload was not preserved in referenced spill artifact")
					}
				} else if !spillArtifactOnDiskHolds(hostDir, raw) {
					t.Fatalf("full raw payload was not preserved in spill artifact on disk")
				}
			})
		}
	}

	// 3. Pre-framed payload whose original closing delimiter would be severed by
	//    truncation must unwrap, spill the inner payload, fit within maxBytes,
	//    and emit a fresh validly closed datamark frame.
	t.Run("preframed_payload_exceeding_cap_reframed_cleanly", func(t *testing.T) {
		maxCap := overhead + 256
		loop, dataDir := newFramingBoundaryPromptLoop(t, maxCap)
		inner := strings.Repeat("preframed-body-line\n", 80)
		preframed := datamark.Frame(frameSource, inner, time.Now().UTC())
		if len(preframed) <= maxCap {
			t.Fatalf("fixture sanity: preframed len=%d must exceed cap=%d", len(preframed), maxCap)
		}
		got := loop.Batch.fitToolOutput(t.Context(), sess, "command", map[string]any{}, preframed, true, toolOutputFraming{frameSource: frameSource}, settings.SessionLimits{MaxToolResultBytes: maxCap, MaxToolSpillBytes: capPropertySpillBytes})
		if got.reject != nil {
			t.Fatalf("unexpected reject for preframed payload: %+v", got.reject)
		}
		run := toolInvocation{content: got.content, facts: got.facts}
		msg := loop.Tools.composeToolResultMessage(t.Context(), sess, sess.ID, api.ToolCall{ID: "tc-2", Name: "command"}, "asst-2", api.MessageOriginRetrieval, &run)
		run.presentation(msg.Origin, "command").frame(&msg)
		if len(msg.Content)+len(run.facts.HostNote) > maxCap {
			t.Fatalf("reframed emitted content len=%d exceeds cap=%d", len(msg.Content), maxCap)
		}
		assertValidClosedDatamarkFrame(t, msg.Content)
		if !spillHolds(project.HostDataDir(dataDir, sess.ProjectID), msg.Content+run.facts.HostNote, inner) {
			t.Fatalf("unwrapped inner payload was not preserved in spill artifact")
		}
	})

	// 4. Unclosed frame prefix must NOT be dropped by datamark.Unwrap, and
	//    a well-formed frame with a trailing newline preserves that newline.
	t.Run("unwrap_datamark_frame_boundaries", func(t *testing.T) {
		unclosed := "⟪external:deadbeef⟫\nsource: command · retrieved 2026-12-13T00:00:00Z\n" +
			datamark.UntrustedTeaching + "\n\npartial body without close"
		if got, ok := datamark.Unwrap(unclosed); ok || got != unclosed {
			t.Fatalf("unclosed frame must not drop prefix: ok=%v got=%q", ok, got)
		}
		withNL := "line1\nline2\n"
		framed := datamark.Frame(frameSource, withNL, time.Now().UTC())
		got, ok := datamark.Unwrap(framed)
		if !ok || got != withNL {
			t.Fatalf("well-formed frame with trailing newline: ok=%v got=%q want=%q", ok, got, withNL)
		}
	})
}

func TestEnforceCommittedToolWireCapWithHandlesAndImpossibleCap(t *testing.T) {
	handle := "command#1"
	jsonBody := `{"stdout":"UTF8_SENTINEL ` + strings.Repeat("abc", 120) + `","status":0}`
	banner := "\n\nSpilled to `tool-output/x.txt`\nCode: TOOL_OUTPUT_TRUNCATED"
	tagged := guidance.PrependHandleTag(jsonBody, handle)

	// (a) Near-cap: fits within 512 bytes preserving handle, valid JSON, stdout sentinel, and code.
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
	testutil.FailErr(t, "near-cap committed wire cap", enforceCommittedToolWireCap(512, &msgFit, banner))
	if gotBytes := toolWireProjectionBytes(msgFit); gotBytes > 512 {
		t.Fatalf("near-cap projected wire bytes = %d exceeds 512", gotBytes)
	}
	if !strings.Contains(msgFit.Content, "Code: TOOL_OUTPUT_TRUNCATED") {
		t.Fatalf("near-cap fit lost truncation code: %q", msgFit.Content)
	}
	afterTag := strings.TrimSpace(strings.TrimPrefix(msgFit.Content, "["+handle+"]"))
	sep := strings.LastIndex(afterTag, "\n\n")
	if sep <= 0 {
		t.Fatalf("expected structured JSON body before banner: %q", msgFit.Content)
	}
	var parsedCmd struct {
		Stdout string `json:"stdout"`
		Status int    `json:"status"`
	}
	testutil.FailErr(t, "unmarshal fitted command JSON", json.Unmarshal([]byte(afterTag[:sep]), &parsedCmd))
	if !strings.Contains(parsedCmd.Stdout, "UTF8_SENTINEL") {
		t.Fatalf("fitted command JSON stdout missing sentinel: %q", parsedCmd.Stdout)
	}

	// (b) Unshrinkable structured JSON at mid cap (140 bytes): never drops JSON while
	//     claiming completed; emits bounded TOOL_RESULT_TOO_LARGE refusal within cap.
	msgMid := api.Message{
		ID:              "m-mid",
		Role:            api.MessageRoleTool,
		Origin:          api.MessageOriginTool,
		Authority:       api.ContentAuthorityNone,
		TrustTier:       api.ContentTrustTierUntrusted,
		Content:         tagged,
		EvidenceHandles: []string{handle},
		ToolResult: &api.ToolResult{
			Tool:       "command",
			ToolCallID: "tc-mid",
			Content:    tagged,
			Outcome:    api.ToolResultOutcomeCompleted,
		},
	}
	testutil.FailErr(t, "mid-cap bounded refusal", enforceCommittedToolWireCap(140, &msgMid, banner))
	if gotBytes := toolWireProjectionBytes(msgMid); gotBytes > 140 {
		t.Fatalf("mid-cap bounded refusal wire bytes = %d exceeds 140", gotBytes)
	}
	if msgMid.ToolResult.Outcome != api.ToolResultOutcomeRejected || !slices.Contains(msgMid.ToolResult.Codes, policycode.ToolResultTooLarge.String()) {
		t.Fatalf("mid-cap expected rejected %s, got outcome=%q codes=%v", policycode.ToolResultTooLarge, msgMid.ToolResult.Outcome, msgMid.ToolResult.Codes)
	}

	// (c) Impossible cap (12 bytes < data header overhead): must propagate explicit error.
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
	if err := enforceCommittedToolWireCap(12, &msgTiny, banner); err == nil || !strings.Contains(err.Error(), policycode.ToolResultTooLarge.String()) {
		t.Fatalf("impossible cap expected explicit %s error, got %v", policycode.ToolResultTooLarge, err)
	}
}

func TestEnforceCommittedToolWireCapPreRejectedMetadata(t *testing.T) {
	makePreRejected := func(id, rev string) api.Message {
		body := "Refused oversized output: " + strings.Repeat("detail ", 40)
		return api.Message{
			ID:        id,
			Role:      api.MessageRoleTool,
			Origin:    api.MessageOriginTool,
			Authority: api.ContentAuthorityNone,
			TrustTier: api.ContentTrustTierUntrusted,
			Content:   body,
			ToolResult: &api.ToolResult{
				Tool:       "command",
				ToolCallID: "tc-" + id,
				Content:    body,
				Outcome:    api.ToolResultOutcomeRejected,
				Codes:      []string{policycode.ToolResultTooLarge.String()},
				Invocation: &api.InvocationReceipt{
					ID:             "inv-" + id,
					Tool:           "command",
					ToolCallID:     "tc-" + id,
					Status:         api.InvocationStatusRejected,
					Invoked:        new(false),
					SourceRevision: rev,
					Failure:        &api.InvocationFailure{Code: policycode.ToolResultTooLarge.String()},
				},
			},
		}
	}

	// Fit case: cap accommodates invocation metadata + compact refusal.
	msgPreFit := makePreRejected("pre-fit", "rev-1")
	metaOverhead := toolWireProjectionBytes(msgPreFit) - len(msgPreFit.Content)
	fitCap := metaOverhead + len("[truncated] Code: "+policycode.ToolResultTooLarge.String()) + 8
	testutil.FailErr(t, "pre-rejected fit within cap", enforceCommittedToolWireCap(fitCap, &msgPreFit, ""))
	if gotBytes := toolWireProjectionBytes(msgPreFit); gotBytes > fitCap {
		t.Fatalf("pre-rejected projected wire bytes = %d exceeds cap %d", gotBytes, fitCap)
	}
	if msgPreFit.ToolResult.Invocation == nil || msgPreFit.ToolResult.Invocation.ID != "inv-pre-fit" {
		t.Fatalf("pre-rejected fit dropped durable Invocation receipt: %+v", msgPreFit.ToolResult.Invocation)
	}
	if !slices.Contains(msgPreFit.ToolResult.Codes, policycode.ToolResultTooLarge.String()) {
		t.Fatalf("pre-rejected fit dropped durable Codes: %v", msgPreFit.ToolResult.Codes)
	}

	// Oversized metadata case: metadata alone exceeds cap -> must fail closed.
	msgPreOver := makePreRejected("pre-over", strings.Repeat("r", 300))
	overCap := 120
	if err := enforceCommittedToolWireCap(overCap, &msgPreOver, ""); err == nil || !strings.Contains(err.Error(), policycode.ToolResultTooLarge.String()) {
		t.Fatalf("pre-rejected oversized metadata must fail closed with %s, got %v (wire=%d cap=%d)",
			policycode.ToolResultTooLarge, err, toolWireProjectionBytes(msgPreOver), overCap)
	}
	if msgPreOver.ToolResult.Invocation == nil || msgPreOver.ToolResult.Invocation.ID != "inv-pre-over" {
		t.Fatalf("pre-rejected failure dropped durable Invocation receipt: %+v", msgPreOver.ToolResult.Invocation)
	}
}

func TestCommandResultProjectedWireFitConverges(t *testing.T) {
	const startSentinel = "UTF8_START_狼🐺界"
	stdout := startSentinel + "\n" + strings.Repeat("狼🐺界", 400)
	payload, err := json.Marshal(map[string]any{
		"program_id": "prog-utf8-fit",
		"state":      "completed",
		"status":     0,
		"stdout":     stdout,
		"stderr":     "",
		"outputs": []map[string]any{{
			"stream":        "stdout",
			"total_bytes":   len(stdout),
			"total_lines":   2,
			"complete":      true,
			"truncated":     false,
			"head_end_byte": 0,
			"output_path":   ".paintedwolf/tool-output/stdout.log",
		}},
	})
	testutil.FailErr(t, "marshal command payload", err)
	statusZero := 0
	for _, capBytes := range []int{1536, 1024} {
		loop, _ := newFramingBoundaryPromptLoop(t, capBytes)
		sess := &api.Session{ID: "sess-cmd-fit", ProjectID: "proj-cmd-fit"}
		tc := api.ToolCall{ID: "tc-cmd-fit", Name: "command", Args: map[string]any{"command": "cat utf8.txt"}}
		run := toolInvocation{
			content: string(payload),
			facts:   guidance.ToolResultFacts{Outcome: api.ToolResultOutcomeCompleted},
			captures: toolCaptures{callRecord: callRecord{
				commandProgram: &api.CommandProgramReceipt{
					ID:         "prog-utf8-fit",
					State:      "completed",
					StatusCode: &statusZero,
				},
			}},
		}
		_, refused := loop.Batch.fitToolOutputToProjectedWire(
			t.Context(), sess, sess.ID, tc, "asst-cmd-fit", api.MessageOriginTool, tools.ToolContext{}, settings.SessionLimits{MaxToolResultBytes: capBytes, MaxToolSpillBytes: capPropertySpillBytes}, &run,
		)
		if refused {
			t.Fatalf("cap=%d unexpectedly refused valid command payload: %q", capBytes, run.content)
		}
		msg := loop.Tools.composeToolResultMessage(t.Context(), sess, sess.ID, tc, "asst-cmd-fit", api.MessageOriginTool, &run)
		msg.ToolResult.Invocation = &api.InvocationReceipt{
			ID:         uuid.Nil.String(),
			Tool:       tc.Name,
			ToolCallID: tc.ID,
			Status:     api.InvocationStatusCompleted,
			Invoked:    new(true),
		}
		tagged := guidance.PrependHandleTag(msg.Content, "command#9999")
		msg.Content = tagged
		msg.ToolResult.Content = tagged
		msg.EvidenceHandles = []string{"command#9999"}
		testutil.FailErr(t, "finalize command result", enforceCommittedToolWireCap(capBytes, &msg, run.facts.HostNote))
		gotBytes := toolWireProjectionBytes(msg)
		if gotBytes > capBytes {
			t.Fatalf("cap=%d projected wire bytes = %d exceeds cap", capBytes, gotBytes)
		}
		if !utf8.ValidString(msg.Content) {
			t.Fatalf("cap=%d produced invalid UTF-8", capBytes)
		}
		if !strings.Contains(msg.Content, startSentinel) {
			t.Fatalf("cap=%d missing start sentinel in bounded output: %q", capBytes, msg.Content)
		}
		if !strings.Contains(msg.Content, "Code: TOOL_OUTPUT_TRUNCATED") {
			t.Fatalf("cap=%d missing TOOL_OUTPUT_TRUNCATED banner: %q", capBytes, msg.Content)
		}
		_, body, _, _ := hostmarker.SplitToolJSONBody(msg.Content)
		var shown struct {
			Stdout  string
			Outputs []api.CommandProgramOutputWindow
		}
		testutil.FailErr(t, "decode shown result", json.Unmarshal([]byte(body), &shown))
		if len(shown.Outputs) != 1 {
			t.Fatalf("cap=%d windows %+v", capBytes, shown.Outputs)
		}
		window := shown.Outputs[0]
		head, tail, _ := strings.Cut(shown.Stdout, "…")
		if end := stdout[window.TailStartByte:]; !window.Truncated || head != stdout[:window.HeadEndByte] || tail != end && tail != "\n"+end ||
			window.OmittedBytes != window.TailStartByte-window.HeadEndByte {
			t.Fatalf("cap=%d window %+v does not describe %q", capBytes, window, shown.Stdout)
		}
	}
}

func TestCodeOnlyBannerRequiresDeclaredStructuredSpillLocator(t *testing.T) {
	const spillPath = "tool-output/0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef.txt"
	const verboseHint = "Full output spilled to `" + spillPath + "`; inspect slices with sed or read instead of replaying."
	facts := compactSpillFacts{
		spillPath:        spillPath,
		spillCapped:      false,
		commandReachable: true,
	}
	codeBanner := "Code: TOOL_OUTPUT_TRUNCATED"
	pathOnlyBanner := compactOutputBanner("TOOL_OUTPUT_TRUNCATED", compactSpillFacts{spillPath: spillPath})

	minFitJSON := func(payload string) string {
		cur := payload
		for {
			next, ok := tooloutput.FitWireJSON(payload, len(cur)-1)
			if !ok || len(next) >= len(cur) {
				return cur
			}
			cur = next
		}
	}

	incidentalPayload, err := json.Marshal(map[string]any{
		"program_id": "prog-incidental-locator",
		"state":      "completed",
		"status":     0,
		"note":       "incidental text " + spillPath,
		"stdout":     strings.Repeat("x", 300),
	})
	testutil.FailErr(t, "marshal incidental payload", err)
	minIncidental := minFitJSON(string(incidentalPayload))
	if !strings.Contains(minIncidental, spillPath) {
		t.Fatalf("test setup: expected incidental spillPath substring to survive compaction in note: %q", minIncidental)
	}
	tightIncidentalCap := len(minIncidental) + 2 + len(codeBanner) + 4
	if len(minIncidental)+2+len(pathOnlyBanner) <= tightIncidentalCap {
		t.Fatalf("test setup: pathOnlyBanner unexpectedly fits (%d <= %d)", len(minIncidental)+2+len(pathOnlyBanner), tightIncidentalCap)
	}
	if got, _ := fitTruncatedToolOutputWithBanner(string(incidentalPayload), string(incidentalPayload), "TOOL_OUTPUT_TRUNCATED", verboseHint, facts, tightIncidentalCap); got != "" {
		t.Fatalf("incidental text containing spillPath must not qualify for code-only banner, got %q", got)
	}

	declaredBase, err := json.Marshal(map[string]any{
		"program_id": "prog-declared-locator",
		"state":      "completed",
		"status":     0,
		"stdout":     strings.Repeat("y", 400),
	})
	testutil.FailErr(t, "marshal declared payload", err)
	declaredWithLocator := tooloutput.InjectWireSpillPath(string(declaredBase), spillPath)
	minDeclared := minFitJSON(declaredWithLocator)
	tightDeclaredCap := len(minDeclared) + 2 + len(codeBanner) + 4
	if len(minDeclared)+2+len(pathOnlyBanner) <= tightDeclaredCap {
		t.Fatalf("test setup: pathOnlyBanner unexpectedly fits declared payload (%d <= %d)", len(minDeclared)+2+len(pathOnlyBanner), tightDeclaredCap)
	}
	got, note := fitTruncatedToolOutputWithBanner(declaredWithLocator, declaredWithLocator, "TOOL_OUTPUT_TRUNCATED", verboseHint, facts, tightDeclaredCap)
	if got == "" {
		t.Fatalf("declared wire_spill_path should qualify for code-only banner under cap=%d", tightDeclaredCap)
	}
	if len(got)+len(note) > tightDeclaredCap {
		t.Fatalf("fitted output len=%d exceeds cap=%d", len(got), tightDeclaredCap)
	}
	if note != "\n\n"+codeBanner {
		t.Fatalf("expected code-only banner suffix %q, got %q", codeBanner, got)
	}
	if !structuredJSONCarriesSpillLocator(got, facts) {
		t.Fatalf("fitted output lost declared wire_spill_path=%q: %q", spillPath, got)
	}

	cappedFacts := compactSpillFacts{
		spillPath:        spillPath,
		spillCapped:      true,
		commandReachable: true,
	}
	if gotCapped, _ := fitTruncatedToolOutputWithBanner(declaredWithLocator, declaredWithLocator, "TOOL_OUTPUT_SPILL_CAPPED", verboseHint, cappedFacts, tightDeclaredCap); gotCapped != "" {
		t.Fatalf("capped spill must not downgrade to code-only banner, got %q", gotCapped)
	}
}

func TestToolOutputRefitPreservesTruncation(t *testing.T) {
	const mark = runeclamp.TruncatedSuffix
	const hint = "spill available"
	prefix := strings.Repeat("a", 100)
	for _, notice := range []struct{ name, code string }{
		{"plain", ""},
		{"notice", policycode.ToolOutputTruncated.String()},
	} {
		banner := guidance.AppendOutputBanner("", notice.code, hint)
		for _, tc := range []struct {
			name, body string
			budget     int
			want       string
		}{
			{"just_over", prefix + mark, len(prefix) + len(mark) - 5, prefix[:95] + mark},
			{"far_over", prefix + "界" + prefix + mark, len(prefix) + len(mark) + 1, prefix + mark},
			{"mark_only", prefix + mark, len(mark), mark},
			{"mark_too_large", "abc" + mark, len(mark) - 1, "abc"},
			{"marked_fits", prefix + mark, len(prefix) + len(mark), prefix + mark},
			{"whole_fits", prefix, len(prefix), prefix},
			{"first_cut", prefix, 50 + len(mark), prefix[:50] + mark},
		} {
			input := tc.body
			want := guidance.AppendOutputBanner(tc.want, notice.code, hint)
			limit := tc.budget + len(want) - len(tc.want)
			t.Run(notice.name+"/"+tc.name+"/preview", func(t *testing.T) {
				got, gotBanner := fitTruncatedToolOutputWithBanner(tc.body, "", notice.code, hint, compactSpillFacts{}, limit)
				wantNote := ""
				if banner != "" {
					wantNote = "\n\n" + banner
				}
				if gotBanner != wantNote || !strings.HasPrefix(tc.body, got) || len(got)+len(gotBanner) > limit || got == "" {
					t.Fatalf("preview = %q, banner = %q, want non-empty prefix of body with note %q within %d bytes", got, gotBanner, wantNote, limit)
				}
			})
			t.Run(notice.name+"/"+tc.name+"/committed", func(t *testing.T) {
				msg := api.Message{
					ID: "m", Role: api.MessageRoleTool, Origin: api.MessageOriginTool,
					Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierUntrusted,
					Content:    input,
					ToolResult: &api.ToolResult{Tool: "command", ToolCallID: "tc", Content: input, Outcome: api.ToolResultOutcomeCompleted},
				}
				wireLimit := limit + toolWireProjectionBytes(msg) - len(input)
				testutil.FailErr(t, "committed wire cap", enforceCommittedToolWireCap(wireLimit, &msg, want[len(tc.want):]))
				if msg.Content != want || msg.ToolResult.Content != want || msg.ToolResult.Outcome != api.ToolResultOutcomeCompleted {
					t.Fatalf("message = %q, result = %q (%v), want completed %q", msg.Content, msg.ToolResult.Content, msg.ToolResult.Outcome, want)
				}
				if got := toolWireProjectionBytes(msg); got > wireLimit {
					t.Fatalf("projected wire bytes = %d exceed %d", got, wireLimit)
				}
			})
		}
	}
}

// Only the notice the host appended survives the committed-wire trim; a tool's
// own trailing paragraph is trimmed like the rest of its output, whatever it says.
func TestEnforceCommittedToolWireCapKeepsOnlyHostBanner(t *testing.T) {
	toolTail := "Code: TOOL_OUTPUT_TRUNCATED"
	hostBanner := guidance.AppendOutputBanner("", "TOOL_OUTPUT_TRUNCATED", "Output truncated.")
	body := strings.Repeat("line of tool output\n", 40)
	for _, tc := range []struct {
		name, content, banner, kept string
	}{
		{"host banner", body, "\n\n" + hostBanner, hostBanner},
		{"tool-authored tail", body + "\n\n" + toolTail, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := api.Message{
				ID: "m", Role: api.MessageRoleTool, Origin: api.MessageOriginTool,
				Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierUntrusted,
				Content:    tc.content,
				ToolResult: &api.ToolResult{Tool: "command", ToolCallID: "tc", Content: tc.content, Outcome: api.ToolResultOutcomeCompleted},
			}
			testutil.FailErr(t, "committed wire cap", enforceCommittedToolWireCap(400, &msg, tc.banner))
			if got := toolWireProjectionBytes(msg); got > 400 {
				t.Fatalf("projected wire bytes = %d exceed 400", got)
			}
			if msg.ToolResult.Outcome != api.ToolResultOutcomeCompleted {
				t.Fatalf("trim refused output that fits: %q", msg.Content)
			}
			if tc.kept != "" && !strings.HasSuffix(msg.Content, "\n\n"+tc.kept) {
				t.Fatalf("host banner not kept intact: %q", msg.Content)
			}
			if tc.kept == "" && strings.HasSuffix(msg.Content, toolTail) {
				t.Fatalf("tool-authored tail was preserved as a host banner: %q", msg.Content)
			}
		})
	}
}

func TestTurnKeepsStartLimitsCapWhenLaterLimitsReadsFail(t *testing.T) {
	var calls int
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
			calls++
			if calls > 1 {
				return settings.SessionLimits{}, errors.New("settings store unavailable")
			}
			return settings.SessionLimits{MaxToolResultBytes: 120, MaxToolSpillBytes: capPropertySpillBytes}, nil
		}},
		Closeout: CloseoutDeps{HintConfig: loadCoordinatorTestHintConfig(t)},
		Tools:    ToolsDeps{PolicyCode: stockPolicyCode, DataDir: t.TempDir()},
	})
	sess := &api.Session{ID: "cap-sess", ProjectID: "cap-proj"}
	limits, err := loop.Context.Deps.Limits(t.Context(), sess)
	testutil.FailErr(t, "initial limits read", err)
	got := loop.Batch.fitToolOutput(t.Context(), sess, "command", map[string]any{}, strings.Repeat("x", 400), true, toolOutputFraming{}, limits)
	if calls != 1 {
		t.Fatalf("fitToolOutput re-read limits (%d calls), want 1", calls)
	}
	if len(got.content) > 120 {
		t.Fatalf("fitted content len = %d, want <= 120", len(got.content))
	}
}

func TestEvidenceMatchesDeliveredToolBody(t *testing.T) {
	const limit = 4096
	const pending = "pending_feedback: review-438"
	sess := &api.Session{ID: "session", ProjectID: "project"}
	large := strings.Repeat("line of text ", 1200)
	lines := make([]string, 120)
	for i := range lines {
		lines[i] = strings.Repeat("word ", 20)
	}
	numbered, err := json.Marshal(map[string]any{"path": "main.go", "content": hostmarker.FormatNumberedLines(lines, 1)})
	testutil.FailErr(t, "marshal numbered read", err)
	for _, tc := range []struct {
		name, body string
		cut        bool
	}{
		{"opaque", large, true},
		{"numbered", string(numbered), true},
		{"structured", `{"path":"main.go","content":"` + large + `"}`, true},
		{"multiple additions", "  observed\n\n" + pending + "\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			loop, _ := newFramingBoundaryPromptLoop(t, limit)
			call := api.ToolCall{ID: "read-1", Name: "read", Args: map[string]any{"path": "main.go"}}
			enricher := guidance.NewToolOutputEnricher(loadCoordinatorTestHintConfig(t), nil, nil)
			input := guidance.EnrichInput{
				Session: sess, Tool: call.Name, Output: tc.body,
				Args:  map[string]any{"_pending_feedback_line": pending},
				Facts: guidance.ToolResultFacts{}.WithCode(policycode.InvocationSettlementRefused),
			}
			result := enricher.Enrich(ctx, input)
			run := toolInvocation{invoked: true, content: result.Body, facts: result.Facts}
			if _, refused := loop.Batch.fitToolOutputToProjectedWire(ctx, sess, sess.ID, call, "answer", api.MessageOriginTool, tools.ToolContext{}, settings.SessionLimits{MaxToolResultBytes: limit}, &run); refused {
				t.Fatal("deliverable tool result refused")
			}
			msg := loop.Tools.composeToolResultMessage(ctx, sess, sess.ID, call, "answer", api.MessageOriginTool, &run)
			var saved string
			loop.Batch.Tools.Deps.CommitEvidenceToolResult = func(_ context.Context, _ string, _ *api.Session, _ string, _ map[string]any, output evidence.ToolOutput, _ string, _ evidence.DeliveryCheck) (string, string, error) {
				saved = output.Body
				return "read#1", output.Body, nil
			}
			testutil.FailErr(t, "commit", loop.Batch.enrichToolRow(ctx, sess.ID, sess, call.Name, call.Args, &msg, nil, true, run.presentation(msg.Origin, call.Name), &promptLoopTurnState{limits: settings.SessionLimits{MaxToolResultBytes: limit}}))
			prefix := "[read#1]\n" + saved
			notes, ok := strings.CutPrefix(msg.Content, prefix)
			if !ok || notes != run.facts.HostNote || !strings.Contains(notes, pending) || !result.Facts.RenderedCode(policycode.InvocationSettlementRefused) ||
				msg.Content != msg.ToolResult.Content || toolWireProjectionBytes(msg) > limit {
				t.Fatalf("message does not preserve evidence and complete feedback: saved %d, message %d, notes %d", len(saved), len(msg.Content), len(notes))
			}
			if tc.name == "opaque" && !strings.HasPrefix(tc.body, saved) {
				t.Fatal("opaque evidence is not an exact prefix of the tool result")
			}
			if !tc.cut && saved != tc.body {
				t.Fatal("uncut evidence changed")
			}
			cutCode := policycode.ToolOutputTruncated
			if tc.name == "numbered" {
				cutCode = policycode.ToolSurveyByteClamped
				var page struct {
					End int `json:"end_line"`
				}
				testutil.FailErr(t, "decode retained read", json.Unmarshal([]byte(saved), &page))
				if page.End <= 0 || page.End >= len(lines) || strings.Contains(saved, cutCode.String()) {
					t.Fatal("survey did not preserve its range separately from the notice")
				}
			}
			if tc.cut && (len(saved) == 0 || len(saved) >= len(tc.body) || strings.Contains(saved, pending) || !run.facts.HasCode(cutCode)) {
				t.Fatal("incorrect cut or host feedback in evidence")
			}
			if json.Valid([]byte(tc.body)) && !json.Valid([]byte(saved)) {
				t.Fatal("cut structured evidence is not JSON")
			}
		})
	}
}

func TestEvidencePublicationChecksStampedAndTransientWire(t *testing.T) {
	const limit = 1024
	for _, mode := range []string{"stamped", "transient", "fits"} {
		t.Run(mode, func(t *testing.T) {
			loop, _ := newFramingBoundaryPromptLoop(t, limit)
			sess := &api.Session{ID: "session", ProjectID: "project"}
			row := api.Message{
				Role: api.MessageRoleTool, Origin: api.MessageOriginTool, Content: "observed",
				ToolResult: &api.ToolResult{Tool: "read", Content: "observed", Outcome: api.ToolResultOutcomeCompleted},
			}
			raw := deliveryCopy(&row)
			raw.Content = "original"
			if mode == "transient" {
				raw.Content = strings.Repeat("a", limit)
			}
			raw.ToolResult.Content = raw.Content
			transient := &raw
			published := false
			st := &promptLoopTurnState{limits: settings.SessionLimits{MaxToolResultBytes: limit}}
			loop.Batch.Tools.Deps.CommitEvidenceToolResult = func(_ context.Context, _ string, _ *api.Session, _ string, _ map[string]any, output evidence.ToolOutput, _ string, check evidence.DeliveryCheck) (string, string, error) {
				body := output.Body
				if mode == "stamped" {
					body += strings.Repeat("a", limit)
				}
				if err := check("read#1", body); err != nil {
					return "", "", err
				}
				published = true
				return "read#1", body, nil
			}
			view := toolPresentation{note: "\n\nhost feedback"}
			testutil.FailErr(t, "project delivery", loop.Batch.enrichToolRow(t.Context(), sess.ID, sess, "read", nil, &row, &transient, true, view, st))
			if mode == "fits" {
				if !published || row.Content != "[read#1]\nobserved"+view.note || transient == nil || transient.Content != "original"+view.note {
					t.Fatal("fitting observation lost its evidence or feedback")
				}
			} else if published || transient != nil || len(row.EvidenceHandles) != 0 || row.ToolResult.Outcome != api.ToolResultOutcomeRejected || toolWireProjectionBytes(row) > limit {
				t.Fatal("refusal left an observation, raw overlay or oversized message")
			}
		})
	}
}
