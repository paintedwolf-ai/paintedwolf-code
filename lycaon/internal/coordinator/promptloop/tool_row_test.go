package promptloop

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/datamark"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

// shorteningCodes say a result was not delivered whole.
var shorteningCodes = []policycode.Code{policycode.ToolOutputTruncated, policycode.ToolOutputSpillCapped, policycode.ToolSurveyByteClamped, policycode.OverlayPromoteSpill}

// refusalCodes are the refusals a result past its limits may earn.
var refusalCodes = []policycode.Code{policycode.ToolResultTooLarge, policycode.ToolOutputSpillCapExceeded, policycode.ToolOutputSpillUnavailable}

func hasAnyCode(result *api.ToolResult, codes []policycode.Code) bool {
	return slices.ContainsFunc(codes, func(code policycode.Code) bool { return slices.Contains(result.Codes, code.String()) })
}

// Every tool's result is stored and shown as the same bytes within the limit,
// whole when it fits and announced as shortened or refused when it does not,
// beside evidence of the whole redacted text and with the receipt the ledger
// recorded.
func TestEveryToolResultIsOneRow(t *testing.T) {
	ids, err := toolstest.ParseCatalogToolIDs()
	testutil.FailErr(t, "read the tool catalog", err)
	if len(ids) == 0 {
		t.Fatal("the tool catalog names no tools")
	}
	shapes := map[string]func(*testing.T, int) string{
		"text": func(_ *testing.T, count int) string { return resultText(count) },
		"json": resultJSON,
	}
	for _, limit := range []int{settings.MinToolResultBytes, 4 * settings.MinToolResultBytes} {
		harness := newRowHarness(t, limit)
		for _, tool := range ids {
			effective := limit
			if tooloutput.IsOverlayPromoteTool(tool) {
				effective = tooloutput.OverlayToolResultMaxBytes(limit)
			}
			for shape, render := range shapes {
				var captures toolCaptures
				if tool == "command" {
					status := 0
					captures.commandProgram = &api.CommandProgramReceipt{ID: "program-1", State: "completed", StatusCode: &status}
				}
				// What the row adds to its text puts the boundary below the limit.
				probe := harness.outcome(t, tool, render(t, 1), api.MessageOriginTool, captures)
				room := effective - toolWireProjectionBytes(wholeRow(probe.toolMsg, tool)) + 1
				for _, size := range []int{1, room - 1, room, room + 1, room + 256, 2 * effective, rowSpillBytes + 1} {
					for _, secret := range []bool{false, true} {
						for _, parallel := range []bool{false, true} {
							content := render(t, size)
							if secret {
								content = strings.Replace(content, "xxxx", storageBoundarySecret, 1)
							}
							harness.observed, harness.rows, harness.ledger.recorded = nil, nil, nil
							out := harness.outcome(t, tool, content, api.MessageOriginTool, captures)
							composed := out.toolMsg
							shown, err := harness.commit(t, &out, parallel)
							name := fmt.Sprintf("%s %s limit=%d size=%d secret=%v parallel=%v", tool, shape, limit, size, secret, parallel)
							if err != nil {
								t.Errorf("%s: the result ended the turn: %v", name, err)
								continue
							}
							if problem := rowProblem(t, harness, composed, shown, tool, effective); problem != "" {
								t.Errorf("%s: %s", name, problem)
							}
						}
					}
				}
			}
		}
	}
}

// wholeRow is the redacted row that would hold all of composed's text.
func wholeRow(composed api.Message, tool string) api.Message {
	redacted, _ := testStorageRedactor(context.Background(), composed)
	return withMessageText(redacted, strings.TrimSpace("["+tool+"#1]\n"+strings.TrimSpace(redacted.Content)))
}

// rowProblem names how the committed row breaks the contract for composed.
func rowProblem(t *testing.T, h *rowHarness, composed, shown api.Message, tool string, limit int) string {
	t.Helper()
	if len(h.rows) != 1 || len(h.observed) != 1 || len(h.ledger.recorded) != 1 {
		return fmt.Sprintf("stored %d rows, %d observations and %d receipts", len(h.rows), len(h.observed), len(h.ledger.recorded))
	}
	row := h.rows[0]
	whole := wholeRow(composed, tool)
	bound := whole
	bindReviewResult(&bound, h.st)
	redacted, _ := testStorageRedactor(t.Context(), composed)
	switch {
	case h.observed[0] != redacted.Content:
		return "the evidence is not the whole redacted text"
	case !reflect.DeepEqual(*row.ToolResult.Invocation, h.ledger.recorded[0]):
		return "the row shows another receipt than the ledger recorded"
	case row.Content != row.ToolResult.Content:
		return "the row holds two texts"
	case !slices.Equal(row.EvidenceHandles, []string{tool + "#1"}) || !strings.HasPrefix(row.Content, "["+tool+"#1]"):
		return "the row lost its handle"
	case row.WorkflowRunID != bound.WorkflowRunID:
		return "the row lost its review binding"
	case strings.Contains(row.Content, storageBoundarySecret):
		return "the row holds a secret"
	case toolWireProjectionBytes(row) > limit:
		return fmt.Sprintf("the row projects to %d bytes", toolWireProjectionBytes(row))
	case toolWireProjectionBytes(shown) > limit:
		return fmt.Sprintf("the model is shown %d bytes", toolWireProjectionBytes(shown))
	}
	shortened, refused := hasAnyCode(row.ToolResult, shorteningCodes), hasAnyCode(row.ToolResult, refusalCodes)
	fits := toolWireProjectionBytes(bound) <= limit
	if fits != (row.Content == whole.Content) || fits == (shortened || refused) {
		return fmt.Sprintf("fits=%v shortened=%v refused=%v content=%q", fits, shortened, refused, row.Content[:min(len(row.Content), 200)])
	}
	if !fits && shown.Content != row.Content {
		return "the model is shown other text than the shortened row"
	}
	if refused != (row.ToolResult.Outcome == api.ToolResultOutcomeRejected) || refused != (row.ToolResult.Invocation.Status == api.InvocationStatusRejected) {
		return "the refusal, its row and its receipt disagree"
	}
	if slices.Contains(row.ToolResult.Codes, policycode.ToolOutputTruncated.String()) && !retains(t, h.hostDir, redacted.Content) {
		return "the shortened output is not retained whole"
	}
	return ""
}

// However much a result carries beside its text, its call is answered within
// the smallest limit a session can have.
func TestNoResultEndsTheTurnAtTheSmallestLimit(t *testing.T) {
	bodies := map[string]string{
		"text":            resultText(8 << 10),
		"json":            resultJSON(t, 8<<10),
		"unshrinkable":    `{"meta":{"` + strings.Repeat("k", 8<<10) + `":1}}`,
		"control bytes":   `{"stdout":"` + strings.Repeat(`\u0001`, 4<<10) + `"}`,
		"past spill json": resultJSON(t, rowSpillBytes+1),
		"empty":           "",
	}
	for name, body := range bodies {
		for _, deliveries := range []int{0, 1, 500} {
			for _, detail := range []int{0, 1 << 10, 40 << 10} {
				for _, origin := range []api.MessageOrigin{api.MessageOriginTool, api.MessageOriginRetrieval} {
					for _, outcome := range []api.ToolResultOutcome{api.ToolResultOutcomeCompleted, api.ToolResultOutcomeRejected} {
						harness := newRowHarness(t, settings.MinToolResultBytes)
						captures := toolCaptures{commandProgram: &api.CommandProgramReceipt{ID: "program-1", State: "completed"}}
						for i := range deliveries {
							captures.sourceDeliveries = append(captures.sourceDeliveries, tools.SourceDeliveryTag{
								Handle: "read#" + strconv.Itoa(i+1), Coverage: "internal/service/source.go lines 1-240 of 1200",
							})
						}
						out := harness.outcome(t, "command", body, origin, captures)
						if detail > 0 || outcome == api.ToolResultOutcomeRejected {
							out.toolMsg.ToolResult.Outcome = outcome
							out.toolMsg.ToolResult.Codes = []string{policycode.ToolArgsInvalid.String()}
							out.toolMsg.ToolResult.Feedback = []api.ToolFeedback{{Code: policycode.ToolArgsInvalid.String(), Details: map[string]any{"detail": strings.Repeat("d", detail)}}}
						}
						shown, err := harness.commit(t, &out, false)
						label := fmt.Sprintf("%s deliveries=%d detail=%d origin=%s outcome=%s", name, deliveries, detail, origin, outcome)
						if err != nil {
							t.Errorf("%s: %v", label, err)
							continue
						}
						if size := toolWireProjectionBytes(shown); size > settings.MinToolResultBytes {
							t.Errorf("%s: shown %d bytes", label, size)
						}
						row := harness.rows[0]
						if len(row.EvidenceHandles) != deliveries+1 {
							t.Errorf("%s: the row names %d handles", label, len(row.EvidenceHandles))
						}
						if outcome == api.ToolResultOutcomeRejected && row.ToolResult.Codes[0] != policycode.ToolArgsInvalid.String() {
							t.Errorf("%s: a refusal lost its code: %v", label, row.ToolResult.Codes)
						}
					}
				}
			}
		}
	}
}

// External text keeps one closed provenance frame however it is shortened.
func TestShortenedExternalTextKeepsItsFrame(t *testing.T) {
	for _, preframed := range []bool{false, true} {
		for _, size := range []int{8 << 10, 12<<10 + 1} {
			harness := newRowHarness(t, settings.MinToolResultBytes)
			body := strings.Repeat("狼🐺界\n", size/12)
			content := body
			if preframed {
				content = datamark.Frame("page", body, time.Now().UTC())
			}
			out := harness.outcome(t, "web_fetch", content, api.MessageOriginRetrieval, toolCaptures{})
			shown, err := harness.commit(t, &out, false)
			testutil.FailErr(t, "commit external text", err)
			marked, ok := datamark.Split(strings.TrimPrefix(shown.Content, "[web_fetch#1]\n"))
			if !ok || strings.Count(shown.Content, "⟪external:") != 1 {
				t.Fatalf("preframed=%v: the shortened text is not one frame: %q", preframed, shown.Content)
			}
			if !strings.HasPrefix(marked.Body, "狼🐺界\n") || !strings.Contains(marked.Body, policycode.ToolOutputTruncated.String()) {
				t.Fatalf("preframed=%v: the frame lost its text or its notice: %q", preframed, marked.Body)
			}
			if !retains(t, harness.hostDir, body) && !retains(t, harness.hostDir, strings.TrimSpace(body)) {
				t.Fatalf("preframed=%v: the text is not retained", preframed)
			}
		}
	}
}

// Reloading history before the next request restores the raw text with the
// tags the stored row carries, not a second set of them.
func TestReloadedSecretResultKeepsItsTags(t *testing.T) {
	harness := newRowHarness(t, 0)
	captures := toolCaptures{sourceDeliveries: []tools.SourceDeliveryTag{{Handle: "read#7", Coverage: "a.go lines 1-2 of 9"}}}
	for _, tool := range []string{"command", "read"} {
		harness.rows = nil
		used := captures
		if tool == "command" {
			used.commandProgram = &api.CommandProgramReceipt{ID: "program-1", State: "completed"}
		}
		out := harness.outcome(t, tool, "token="+storageBoundarySecret, api.MessageOriginTool, used)
		shown, err := harness.commit(t, &out, false)
		testutil.FailErr(t, "commit the result", err)
		reloaded := harness.st.applySecretStorageOverlays([]api.Message{harness.rows[0]})
		want := strings.ReplaceAll(harness.rows[0].Content, "[REDACTED]", storageBoundarySecret)
		if shown.Content != want || reloaded[0].Content != want {
			t.Fatalf("%s: shown %q, reloaded %q, want %q", tool, shown.Content, reloaded[0].Content, want)
		}
	}
}

// A receipt the ledger refuses stores nothing of the result; the call is
// answered with a host fault that ends the turn.
func TestRefusedReceiptStoresNoResult(t *testing.T) {
	for _, parallel := range []bool{false, true} {
		harness := newRowHarness(t, settings.MinToolResultBytes)
		harness.ledger.refuse = &invocation.SettlementRefusedError{ReceiptID: "call-1", Violation: errors.New("fixture violation")}
		out := harness.outcome(t, "read", "the result", api.MessageOriginTool, toolCaptures{})
		_, err := harness.commit(t, &out, parallel)
		testutil.FailErr(t, "answer the call", err)
		if out.endTurn == nil || len(harness.rows) != 1 || strings.Contains(harness.rows[0].Content, "the result") ||
			!slices.Contains(harness.rows[0].ToolResult.Codes, policycode.InvocationSettlementRefused.String()) {
			t.Fatalf("parallel=%v: endTurn=%v rows=%+v", parallel, out.endTurn, harness.rows)
		}
	}
}

// A row that was not stored changes nothing a reader of the turn sees.
func TestFailedAppendDeliversNothing(t *testing.T) {
	failure := errors.New("the store is full")
	harness := newRowHarness(t, settings.MinToolResultBytes, func(deps *PromptLoopDeps) {
		deps.Projection.AppendSettledResult = func(_ context.Context, _ string, msg api.Message, _ func(*sql.Tx) error) (api.Message, error) {
			return msg, failure
		}
	})
	out := harness.outcome(t, "read", "token="+storageBoundarySecret, api.MessageOriginTool, toolCaptures{})
	if _, err := harness.commit(t, &out, false); !errors.Is(err, failure) || out.committed || len(harness.st.secretStorageOverlays) != 0 {
		t.Fatalf("err=%v committed=%v overlays=%d", err, out.committed, len(harness.st.secretStorageOverlays))
	}
}

// The code alone is notice enough only when the shown JSON itself declares
// where the retained copy is; the same path in some other member is not that.
func TestCodeOnlyNoticeNeedsADeclaredLocator(t *testing.T) {
	const path = "tool-output/0123456789abcdef.txt"
	code := policycode.ToolOutputTruncated
	notices := []outputNotice{{text: strings.Repeat("n", 4096)}, {text: hostmarker.CodeLine + " " + code.String(), locatorInBody: true}}
	for _, tc := range []struct {
		payload map[string]any
		want    bool
	}{
		{map[string]any{"wire_spill_path": path, "stdout": strings.Repeat("y", 2048)}, true},
		{map[string]any{"note": "see " + path, "stdout": strings.Repeat("y", 2048)}, false},
	} {
		text, err := json.Marshal(tc.payload)
		testutil.FailErr(t, "encode the result", err)
		row := resultRow{stored: api.Message{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "command", ToolCallID: "call-1"}}}
		shorten := rowShortener{row: &row, around: func(text string) string { return text }, maxBytes: 1024}
		body := structuredBody{render: func() string { return string(text) }, key: "wire_spill_path", locator: path}
		if got := shorten.json([]structuredBody{body}, code, notices); got != tc.want {
			t.Fatalf("payload %v: shortened=%v, want %v: %q", tc.payload, got, tc.want, row.content)
		}
	}
}

func TestSpillRecoveryUsesRetainedByteBudget(t *testing.T) {
	for _, path := range []string{"", "tool-output/retained.txt"} {
		for _, size := range []int{1, 8 << 20, (8 << 20) + 1} {
			vars := spillHintVars(tooloutput.WireSpillOutcome{SpillPath: path, SpillBytes: size, OriginalBytes: size + 100}, nil, "")
			cap, ok := vars["max_file_bytes"].(int)
			if !ok || cap <= 0 {
				t.Fatalf("missing read input budget: %#v", vars)
			}
			if vars["spill_readable"] != (path != "" && size <= cap) {
				t.Fatalf("unreadable spill advertised: %#v", vars)
			}
			if vars["spill_bytes"] != size || vars["original_bytes"] != size+100 {
				t.Fatal("retained and original sizes conflated")
			}
		}
	}
}

// Every overlay promotion retains its own whole result, and its notice names it.
func TestOverlayResultsRetainTheirOwnCopies(t *testing.T) {
	harness := newRowHarness(t, settings.MinToolResultBytes)
	paths := map[string]bool{}
	for _, job := range []string{"job-1", "job-2"} {
		tail := `{"result_handle":"w-` + job + `","conflicts":[{"path":"a.go"}],"mode":"preview"}`
		payload := strings.Repeat("x", tooloutput.OverlayToolResultMaxBytes(settings.MinToolResultBytes)) + tail
		shown := harness.mustCommit(t, "preview_overlay", payload)
		path := tooloutput.ToolOutputSpillRelPath(payload)
		if paths[path] || !strings.Contains(shown.Content, path) || !slices.Contains(shown.ToolResult.Codes, policycode.OverlayPromoteSpill.String()) {
			t.Fatalf("%s: codes=%v tail=%q", job, shown.ToolResult.Codes, shown.Content[max(0, len(shown.Content)-300):])
		}
		paths[path] = true
		if !retains(t, harness.hostDir, payload) {
			t.Fatalf("%s: the promotion is not retained whole", job)
		}
	}
}

// A survey keeps the beginning of its page as valid JSON.
func TestShortenedSurveyStaysAPage(t *testing.T) {
	entries := make([]map[string]any, 80)
	for i := range entries {
		entries[i] = map[string]any{"path": strings.Repeat("p", 96) + "/file.go", "type": "file"}
	}
	payload, err := json.Marshal(map[string]any{
		"results": entries, "offset": 0,
		"receipt": map[string]any{"tool": "find", "paths_touched": 80, "bytes_returned": 99999, "truncated": false},
	})
	testutil.FailErr(t, "encode the survey", err)
	shown := newRowHarness(t, settings.MinToolResultBytes).mustCommit(t, "find", string(payload))
	_, body, _, ok := hostmarker.SplitToolJSONBody(shown.Content)
	var page struct{ Results []any }
	if !ok || json.Unmarshal([]byte(body), &page) != nil || len(page.Results) == 0 || len(page.Results) >= len(entries) ||
		!slices.Contains(shown.ToolResult.Codes, policycode.ToolSurveyByteClamped.String()) {
		t.Fatalf("codes=%v kept=%d content=%q", shown.ToolResult.Codes, len(page.Results), shown.Content)
	}
}
