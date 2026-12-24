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

	"github.com/lycaon/lycaon/internal/datamark"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/llm/transcript"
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

// Every tool's result is stored, shown and reloaded as the same bytes within
// the limit, whole when it fits and announced as shortened or refused when it
// does not. Beside it stand evidence of the whole redacted text, the receipt the
// ledger recorded and the source run it reports.
func TestEveryToolResultIsOneRow(t *testing.T) {
	ids, err := toolstest.ParseCatalogToolIDs()
	testutil.FailErr(t, "read the tool catalog", err)
	if len(ids) == 0 {
		t.Fatal("the tool catalog names no tools")
	}
	shapes := map[string]func(*testing.T, int) string{
		"text":     func(_ *testing.T, count int) string { return resultText(count) },
		"json":     resultJSON,
		"page":     resultPage,
		"external": func(_ *testing.T, count int) string { return resultText(count) },
	}
	for _, session := range []struct {
		limit int
		files bool
	}{{settings.MinToolResultBytes, false}, {settings.MinToolResultBytes, true}, {4 * settings.MinToolResultBytes, true}} {
		limit := session.limit
		harness := newRowHarness(t, limit)
		harness.files = session.files
		for _, tool := range ids {
			effective := limit
			if tooloutput.IsOverlayPromoteTool(tool) {
				effective = tooloutput.OverlayToolResultMaxBytes(limit)
			}
			for shape, render := range shapes {
				captures := toolCaptures{sourceRun: &tools.SourceRunCapture{CheckID: "check", IsCheck: true, Verdict: api.SourceVerdictPassed}}
				if tool == "command" {
					status := 0
					captures.commandProgram = &api.CommandProgramReceipt{ID: "program-1", State: "completed", StatusCode: &status}
				}
				// What the row adds to its text puts the boundary below the limit.
				origin := api.MessageOriginTool
				if shape == "external" {
					origin = api.MessageOriginRetrieval
				}
				probe := harness.outcome(t, tool, render(t, 1), origin, captures)
				room := effective - transcript.ProjectedBytes(wholeRow(probe.toolMsg, tool)) + 1
				for _, size := range []int{1, room - 20, room - 1, room, room + 1, room + 256, 2 * effective, rowSpillBytes + 1} {
					for _, secret := range []bool{false, true} {
						for _, parallel := range []bool{false, true} {
							content := render(t, size)
							if secret {
								content = strings.Replace(content, "xxxx", storageBoundarySecret, 1)
							}
							harness.reset()
							out := harness.outcome(t, tool, content, origin, captures)
							composed := out.toolMsg
							shown, err := harness.commit(t, &out, parallel)
							name := fmt.Sprintf("%s %s limit=%d files=%v size=%d secret=%v parallel=%v", tool, shape, limit, session.files, size, secret, parallel)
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
	if len(h.rows) != 1 || len(h.observed) != 1 || len(h.ledger.recorded) != 1 || h.sourceRuns != 1 {
		return fmt.Sprintf("stored %d rows, %d observations, %d receipts and %d source runs", len(h.rows), len(h.observed), len(h.ledger.recorded), h.sourceRuns)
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
	case transcript.ProjectedBytes(row) > limit:
		return fmt.Sprintf("the row projects to %d bytes", transcript.ProjectedBytes(row))
	case transcript.ProjectedBytes(shown) > limit:
		return fmt.Sprintf("the model is shown %d bytes", transcript.ProjectedBytes(shown))
	case h.st.applySecretStorageOverlays([]api.Message{row})[0].Content != shown.Content:
		return "reloading history shows another text"
	case strings.ReplaceAll(shown.Content, storageBoundarySecret, "[REDACTED]") != row.Content:
		return "the model is shown other text than the row holds"
	}
	shortened, refused := hasAnyCode(row.ToolResult, shorteningCodes), hasAnyCode(row.ToolResult, refusalCodes)
	fits := transcript.ProjectedBytes(bound) <= limit
	if fits != (row.Content == whole.Content) || fits == (shortened || refused) {
		return fmt.Sprintf("fits=%v shortened=%v refused=%v content=%q", fits, shortened, refused, row.Content[:min(len(row.Content), 200)])
	}
	if !fits && shown.Content != row.Content {
		return "the model is shown raw text of a shortened row"
	}
	_, shownText, _ := strings.Cut(row.Content, "]\n")
	marked, framed := datamark.Split(shownText)
	if composedFrame := datamark.Framed(composed.Content); !refused && composedFrame != framed {
		return "the text and its provenance frame disagree"
	}
	if shortened && !framed && tooloutput.IsStructuredToolJSON(redacted.Content) {
		if _, _, _, ok := hostmarker.SplitToolJSONBody(shownText); !ok {
			return "the shortened JSON is cut"
		}
	}
	kept := redacted.Content
	if original, ok := datamark.Split(redacted.Content); ok {
		kept = original.Body
	}
	if framed && !strings.HasPrefix(marked.Body, kept[:min(len(kept), 64)]) {
		return "the frame lost the beginning of its text"
	}
	if refused != (row.ToolResult.Outcome == api.ToolResultOutcomeRejected) || refused != (row.ToolResult.Invocation.Status == api.InvocationStatusRejected) {
		return "the refusal, its row and its receipt disagree"
	}
	retained := []policycode.Code{policycode.ToolOutputTruncated, policycode.OverlayPromoteSpill}
	address := tooloutput.ToolOutputSpillDir + "/"
	if len(h.published) == 1 {
		address = h.published[0].OutputPath
		stored, err := json.Marshal(row)
		testutil.FailErr(t, "encode the row", err)
		if strings.Contains(string(stored), h.published[0].BlobRelPath) {
			return "the row names the stored text beside its session file"
		}
	}
	if hasAnyCode(row.ToolResult, retained) && (!retains(t, h.hostDir, kept) || !strings.Contains(row.Content, address)) {
		return "the whole output is not retained where the row says"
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
						if size := transcript.ProjectedBytes(shown); size > settings.MinToolResultBytes {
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

// A step of the commit that fails delivers nothing of the result.
func TestFailedCommitDeliversNothing(t *testing.T) {
	failure := errors.New("the store is full")
	for step, fail := range map[string]func(*PromptLoopDeps){
		"evidence": func(deps *PromptLoopDeps) {
			deps.Tools.CommitEvidenceToolResult = func(context.Context, string, *api.Session, string, map[string]any, string, string) (string, string, error) {
				return "", "", failure
			}
		},
		"program observation": func(deps *PromptLoopDeps) {
			deps.Tools.CommitProgramObservation = func(context.Context, string, string, *api.CommandProgramReceipt, string) (string, error) {
				return "", failure
			}
		},
		"row": func(deps *PromptLoopDeps) {
			deps.Projection.AppendSettledResult = func(_ context.Context, _ string, msg api.Message, _ func(*sql.Tx) error) (api.Message, error) {
				return msg, failure
			}
		},
	} {
		harness := newRowHarness(t, settings.MinToolResultBytes, fail)
		captures := toolCaptures{}
		if step == "program observation" {
			captures.commandProgram = &api.CommandProgramReceipt{ID: "program-1", State: "completed"}
		}
		out := harness.outcome(t, "command", "token="+storageBoundarySecret, api.MessageOriginTool, captures)
		_, err := harness.commit(t, &out, false)
		if !errors.Is(err, failure) || out.committed || len(harness.rows) != 0 || len(harness.st.secretStorageOverlays) != 0 {
			t.Errorf("%s: err=%v committed=%v rows=%d overlays=%d", step, err, out.committed, len(harness.rows), len(harness.st.secretStorageOverlays))
		}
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
