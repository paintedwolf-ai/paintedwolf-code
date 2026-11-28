package contract

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/surveyjson"
	wire "github.com/lycaon/lycaon/pkg/api"
)

const (
	projectionQuote = "the tool delivered this text"
	projectionPath  = "fixture.go"
	projectionURL   = "https://example.test/observation"
	undeliveredText = "a different tool delivered this text"
	transportLabel  = "private transport message label"
	hiddenIdentity  = "hidden invocation identity"
)

type evidenceProjectionRow struct {
	payload   string
	args      map[string]any
	quotes    map[string]string
	forbidden []string
	hidden    []string
	typed     *evidence.Claim
	contract  string
	program   bool
}

func TestEvidenceProducerProjectionExcerpts(t *testing.T) {
	binding, err := evidence.LoadBinding()
	testutil.FailErr(t, "load evidence producers", err)
	producers := binding.DeclaredToolNames()
	if len(producers) == 0 {
		t.Fatal("evidence producer selection is empty")
	}
	rows := projectionRows()
	for _, producer := range producers {
		t.Run(producer, func(t *testing.T) {
			row, ok := rows[producer]
			if !ok {
				t.Fatalf("evidence producer %q has no projection contract row", producer)
			}
			checkEvidenceProjection(t, producer, row)
		})
	}
	for tool := range rows {
		if binding.ToolKind(tool) == "" {
			t.Errorf("projection contract row %q no longer has an evidence producer", tool)
		}
	}
	t.Run("inspect_source_git_head", func(t *testing.T) {
		const reference = "refs/heads/projection-fixture"
		checkEvidenceProjection(t, "inspect_source", evidenceProjectionRow{
			payload: `{"repository":true,"reference":"refs/heads/projection-fixture","commit":"1234567890abcdef1234567890abcdef12345678"}`,
			args:    map[string]any{"operation": "git_head"},
			quotes:  map[string]string{reference: reference},
		})
	})
	t.Run("command_terminal_capture", func(t *testing.T) {
		checkEvidenceProjection(t, "command", evidenceProjectionRow{
			payload: projectionQuote, args: map[string]any{"terminal_capture": true},
			quotes: map[string]string{projectionQuote: projectionQuote},
		})
	})
}

func projectionRows() map[string]evidenceProjectionRow {
	pathArgs := map[string]any{"path": projectionPath}
	text := evidenceProjectionRow{payload: projectionQuote, args: pathArgs, quotes: map[string]string{projectionQuote: projectionQuote}}
	rows := map[string]evidenceProjectionRow{
		"command": {
			program: true,
			payload: "ordinary delivered text\nsay \"hello\" again\npath C:\\work\\sample\nbefore\tafter marker\ncafé λ notes\nUnicode left\u2028right tail\nacross first\nsecond line\nstyled \x1b[31mred\x1b[0m text\n",
			quotes: map[string]string{
				"ordinary delivered text":  "ordinary delivered text",
				"say \"hello\" again":      "say \"hello\" again",
				"path C:\\work\\sample":    "path C:\\work\\sample",
				"before\tafter marker":     "before\tafter marker",
				"café λ notes":             "café λ notes",
				"Unicode left right tail":  "Unicode left\u2028right tail",
				"across first second line": "across first\nsecond line",
				"styled red text":          "styled red text",
			},
			forbidden: []string{"\"state\":"},
			hidden:    []string{"output:program-source:", "program_id", "detail_ref"},
		},
		"recall": {
			payload: `{"hits":[{"hit_id":"hidden-recall-hit-id","path":"fixture.go","body":["recall says \"hello\" today"]}]}`,
			quotes:  map[string]string{"recall says \"hello\" today": "recall says \"hello\" today"},
			hidden:  []string{"hidden-recall-hit-id", "\"hit_id\":"},
		},
		"source_history": {
			payload: `{"mode":"version","path":"fixture.go","content":"     1: version says \"hello\" today","offset":1,"end_line":1,"receipt":{"tool":"source_history"}}`,
			args:    pathArgs,
			quotes:  map[string]string{"version says \"hello\" today": "version says \"hello\" today"},
			hidden:  []string{"\"content\":"},
		},
		"read": {
			payload: `{"path":"fixture.go","offset":1,"end_line":1,"content":"the tool delivered this text","internal":"hidden-uncaptured-read-field"}`, args: pathArgs, quotes: text.quotes,
			forbidden: []string{"hidden-uncaptured-read-field"},
		},
		"grep": {
			payload: `{"matches":[{"path":"fixture.go","line":1,"content":"the tool delivered this text"}],"internal":"hidden-uncaptured-grep-field"}`, args: pathArgs, quotes: text.quotes,
			forbidden: []string{"hidden-uncaptured-grep-field"},
		},
		"summarize": {
			payload: `{"anchors":[{"path":"fixture.go","line":1,"excerpt":"the tool delivered this text"}],"internal":"hidden-uncaptured-summary-field"}`, args: pathArgs, quotes: text.quotes,
			forbidden: []string{"hidden-uncaptured-summary-field"},
		},
		"find": {
			payload: `{"paths":["fixture.go"]}`, args: pathArgs, typed: &evidence.Claim{Path: projectionPath},
			contract: "internal/evidence/fingerprint.go: find indexes paths without a source body",
		},
		"list_dir": {
			payload: `{"entries":[{"path":"fixture.go","kind":"file"}]}`, args: pathArgs, typed: &evidence.Claim{Path: projectionPath},
			contract: "internal/evidence/fingerprint.go: list_dir indexes paths without a source body",
		},
		"web_search": {
			payload: `{"results":[{"url":"https://example.test/observation","title":"the tool delivered this text"}]}`, typed: &evidence.Claim{URL: projectionURL},
			contract: "internal/evidence/verifiers_url.go: URL records verify an observed URL",
		},
		"fetch_url": {
			payload: `{"url":"https://example.test/observation","body":"the tool delivered this text"}`, args: map[string]any{"url": projectionURL}, typed: &evidence.Claim{URL: projectionURL},
			contract: "internal/evidence/verifiers_url.go: URL records verify an observed URL",
		},
		"render_view": {
			payload:  projectionQuote,
			contract: "internal/evidence/verifiers_visual.go: authored visual intent cannot verify observed output",
		},
	}
	rows["command_output"] = auxiliaryProjectionRow(`{"handle":"job-1","cursor":"0","next_cursor":"1","chunks":[{"cursor":1,"stream":"stdout","text":"the background pipeline printed this line"}],"running":false,"exit_code":0}`, "the background pipeline printed this line")
	rows["command_stop"] = auxiliaryProjectionRow(`{"handle":"job-1","stop_requested":true,"running":false,"exit_code":0,"termination_reason":"stopped_by_agent"}`, "stopped_by_agent")
	rows["verify"] = auxiliaryProjectionRow(`{"program_id":"program-1","state":"completed","status":0,"stdout":"the selected tests passed","stderr":""}`, "the selected tests passed")
	rows["inspect_source"] = auxiliaryProjectionRow(`{"program_id":"program-1","state":"completed","status":0,"stdout":"the source fixture was inspected","stderr":""}`, "the source fixture was inspected")
	for _, tool := range strings.Fields(`task instruct_worker stat wc write edit replace_lines restore_version code_rewrite jq_edit delete
preview_overlay promote_overlay reject_overlay shelve_overlay diff
git_commit git_restore git_checkout git_merge git_stash git_branches git_ref git_compare git_stash_list git_status
git_diff git_log git_show git_blame scan_pack scan_list scan_summary scan_query scan_compare
survey_repo skills_read capture_page page_open page_snapshot measure_page secret_generate secret_list secret_revoke
http_request terminal_open terminal_send terminal_read terminal_snapshot terminal_close`) {
		rows[tool] = text
	}
	return rows
}

func auxiliaryProjectionRow(payload, quote string) evidenceProjectionRow {
	return evidenceProjectionRow{
		program: true,
		payload: payload,
		quotes:  map[string]string{quote: quote},
		hidden:  []string{"program_id: program-1", "state: completed", "status_code: 0"},
	}
}

func checkEvidenceProjection(t *testing.T, tool string, row evidenceProjectionRow) {
	t.Helper()
	roots := evidence.CitationRoots{ProjectDir: t.TempDir()}
	content := row.payload
	callID := hiddenIdentity
	var invocation *wire.InvocationReceipt
	var receipt *wire.CommandProgramReceipt
	var rec evidence.Record
	if row.program {
		status := 0
		invocation = &wire.InvocationReceipt{ID: "invocation-1", Tool: tool, ToolCallID: "call-1", Invoked: true}
		callID = invocation.ToolCallID
		receipt = &wire.CommandProgramReceipt{ID: "program-1", ParentReceiptID: invocation.ID, State: "completed", StatusCode: &status}
		if tool == "command" {
			payload, err := surveyjson.Marshal(map[string]any{
				"program_id": receipt.ID, "detail_ref": "output:program-source:" + receipt.ID,
				"state": receipt.State, "status": status, "stdout": content, "stderr": "",
			})
			testutil.FailErr(t, "encode program outcome", err)
			content = string(payload)
		}
		rec = evidence.BuildProgramObservation(tool, receipt, content)
	} else {
		rec = evidence.BuildEvidenceRecordRooted(roots, tool, row.args, content)
	}
	if rec.Kind == "" {
		t.Fatalf("%q produced no evidence record", tool)
	}
	rec.Handle = evidence.FormatHandle(rec.Kind, 1)
	projected := transcript.Project([]wire.Message{{
		ID: transportLabel, Role: wire.MessageRoleTool, Origin: wire.MessageOriginTool,
		Content: "[" + rec.Handle + "]\n" + content, EvidenceHandles: []string{rec.Handle},
		ToolResult: &wire.ToolResult{Tool: tool, ToolCallID: callID,
			Outcome: wire.ToolResultOutcomeCompleted, Invocation: invocation, CommandProgram: receipt},
	}})
	var toolText string
	for _, msg := range projected {
		if msg.Role == wire.MessageRoleTool {
			toolText = msg.Content
		}
	}
	if !strings.Contains(toolText, "["+rec.Handle+"]") {
		t.Fatalf("provider projection did not deliver %s", rec.Handle)
	}
	check := func(excerpt string, want bool) {
		t.Helper()
		if got, reason := evidence.VerifyRecord(rec, evidence.Claim{Handle: rec.Handle, Excerpt: excerpt}); got != want {
			t.Errorf("producer %s excerpt %q verified=%t want=%t, reason=%q", tool, excerpt, got, want, reason)
		}
	}
	if row.contract != "" {
		if row.typed != nil {
			if len(rec.Body) != 0 {
				t.Errorf("typed evidence now captures an excerpt body (%s)", row.contract)
			}
			if ok, reason := evidence.VerifyRecord(rec, *row.typed); !ok {
				t.Errorf("typed claim %+v refused: %q (%s)", *row.typed, reason, row.contract)
			}
		}
		excerpt := projectionQuote
		if row.typed != nil && row.typed.Path != "" {
			excerpt = row.typed.Path
		}
		if row.typed != nil && row.typed.URL != "" {
			excerpt = row.typed.URL
		}
		if !strings.Contains(toolText, excerpt) {
			t.Fatalf("provider omitted the observation %q (%s)", excerpt, row.contract)
		}
		check(excerpt, false)
		ledger := evidence.AssembleLedger([]evidence.Record{rec})
		if got := evidence.ResolveObservation(roots, ledger, rec.Handle, evidence.Triple{Excerpt: excerpt}); got.Verdict.Grounded() {
			t.Errorf("non-quotable observation grounded an excerpt as %s (%s)", got.Verdict, row.contract)
		}
	} else if len(row.quotes) == 0 {
		t.Fatal("quotable producer must exercise a visible quote")
	}
	for excerpt, visible := range row.quotes {
		if !strings.Contains(toolText, visible) {
			t.Errorf("provider omitted fixture evidence %q", visible)
			continue
		}
		check(excerpt, true)
	}
	for _, excerpt := range append([]string{transportLabel, hiddenIdentity, undeliveredText}, row.hidden...) {
		if strings.Contains(toolText, excerpt) {
			t.Errorf("provider exposed hidden transport value %q", excerpt)
		}
		check(excerpt, false)
	}
	for _, excerpt := range row.forbidden {
		check(excerpt, false)
	}
	check(fmt.Sprintf("undelivered payload for %s", tool), false)
}
