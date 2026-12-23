package compaction

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/recall/recallargs"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/tokenest"
	"github.com/lycaon/lycaon/pkg/api"
)

type continuationTestSummarizer func(context.Context, string, string, int) (string, error)

func (s continuationTestSummarizer) Summarize(ctx context.Context, system, input string, maxOutput int) (string, error) {
	return s(ctx, system, input, maxOutput)
}

func recordedExchange(command string, ord int64) []api.Message {
	id := fmt.Sprintf("command-%d", ord)
	handle := fmt.Sprintf("command#%d", ord)
	code := 0
	return []api.Message{
		{ID: id + "-call", Ord: ord, Role: api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{{ID: id, Name: "command", Args: map[string]any{"command": command}}}},
		{ID: id + "-result", Ord: ord + 1, Role: api.MessageRoleTool,
			Content: strings.Repeat("build output ", 1000), EvidenceHandles: []string{handle}, ToolResult: &api.ToolResult{
				Tool: "command", ToolCallID: id,
				Invocation:     &api.InvocationReceipt{ID: id, ToolCallID: id, SourceVerdict: "passed"},
				CommandProgram: &api.CommandProgramReceipt{ParentReceiptID: id, State: "completed", StatusCode: &code},
			}},
	}
}

func TestBaselineRecordsCoveredCommandAndReport(t *testing.T) {
	c := savingsCompactor(t, continuationTestSummarizer(func(context.Context, string, string, int) (string, error) {
		return "", errors.New("fixture provider unavailable")
	}))
	// The command is paired even when the assistant offered other calls in the same row.
	rows := recordedExchange("go test ./inventory", 1)
	rows[0].ToolCalls = append(rows[0].ToolCalls, api.ToolCall{ID: "other", Name: "command", Args: map[string]any{"command": "other call"}})
	rows = append(rows,
		api.Message{ID: "report-3", Ord: 3, Role: api.MessageRoleAssistant, Kind: api.MessageKindCompletionReport, Content: "Inventory checks passed."},
		api.Message{ID: "plain-4", Ord: 4, Role: api.MessageRoleAssistant, Content: "Ordinary assistant text."},
		api.Message{ID: "current", Ord: 5, Role: api.MessageRoleUser, Content: "Continue.", ContextPinned: true},
	)
	_, report, err := c.Compact(recallTestCtx(t), SessionInfo{RecallAvailable: true}, ContextMessagesFromAPI(rows), 1)
	testutil.FailErr(t, "failed synthesis falls back to recorded details", err)
	record := report.Continuation
	if record == nil || len(record.Summary.Facts) != 0 {
		t.Fatalf("baseline record = %+v", record)
	}
	recordedDetails := 0
	for _, src := range record.Sources {
		if src.HasRecordedDetail() {
			recordedDetails++
		}
	}
	if recordedDetails != 2 {
		t.Fatalf("recorded detail sources = %d, want 2: %+v", recordedDetails, record.Sources)
	}
	sources := recoverySources(record.Sources, 16)
	var cmdSrc, reportSrc *CompactedSource
	for i := range sources {
		if len(sources[i].Handles) > 0 && sources[i].Handles[0] == "command#1" {
			cmdSrc = &sources[i]
		}
		if sources[i].MessageID == "report-3" {
			reportSrc = &sources[i]
		}
	}
	if cmdSrc == nil || cmdSrc.Command != "go test ./inventory" || cmdSrc.ExitCode == nil || *cmdSrc.ExitCode != 0 || cmdSrc.Verdict != "passed" || cmdSrc.ProgramState != "completed" {
		t.Fatalf("command source missing recorded facts: %+v", cmdSrc)
	}
	if reportSrc == nil || reportSrc.Conclusion != "Inventory checks passed." {
		t.Fatalf("completion report source missing recorded conclusion: %+v", reportSrc)
	}
	if excerpt := continuationExcerpt(strings.Repeat("🦴", 80)); !utf8.ValidString(excerpt) || len(excerpt) > continuationExcerptBytes {
		t.Fatalf("invalid excerpt: %q", excerpt)
	}
}

func TestPreviouslyProjectedReportSuppliesItsRecordedConclusion(t *testing.T) {
	message := api.Message{Role: api.MessageRoleAssistant, Kind: api.MessageKindCompletionReport,
		Content: "A generated projection", CompactedChunk: &api.CompactedChunkMeta{Strategy: "summarize"},
		CompletionReport: &api.CompletionReportMeta{Headline: "Recorded headline", Summary: "Recorded assessment"}}
	if converted := ContextMessageFromAPI(message); converted.CompletionOpening != message.CompletionReport.Headline {
		t.Fatalf("opening = %q, want the recorded report headline", converted.CompletionOpening)
	}
	message.CompletionReport.Headline = ""
	if converted := ContextMessageFromAPI(message); converted.CompletionOpening != message.CompletionReport.Summary {
		t.Fatalf("opening = %q, want the recorded report assessment", converted.CompletionOpening)
	}
	message.CompletionReport = nil
	if converted := ContextMessageFromAPI(message); converted.CompletionOpening != "" {
		t.Fatalf("opening quoted a projection as the original report: %q", converted.CompletionOpening)
	}
}

func TestContinuationSourcesUnifiedLineAndUniqueHandles(t *testing.T) {
	savingsCompactor(t, nil)
	code0, code2 := 0, 2
	record := &messageview.Continuation{
		Format:     messageview.ContinuationFormat,
		ThroughOrd: 20,
		Window:     32768,
		Reason:     "summarized",
		Sources: []messageview.ContinuationSource{
			{
				MessageID: "cmd-1", Ord: 2, Tool: "command", Handles: []string{"command#10", "command#10"},
				Command: "go test ./alpha",
				Execution: &messageview.ContinuationExecution{
					ExitCode: &code0, SourceVerdict: "passed", ProgramState: "completed",
				},
			},
			{
				MessageID: "cmd-2", Ord: 4, Tool: "command", Handles: []string{"command#10", "command#11"},
				Command: "go test ./beta",
				Execution: &messageview.ContinuationExecution{
					ExitCode: &code2, SourceVerdict: "failed", ProgramState: "stopped", StopCode: "EXIT_NONZERO",
				},
			},
			{
				MessageID: "report-5", Ord: 6, Conclusion: "Alpha passed and beta failed.",
			},
			{
				MessageID: "bare-call", Ord: 8, Tool: "read",
			},
		},
	}

	rendered, err := RenderContinuation(recallTestCtx(t), record, true, 0)
	testutil.FailErr(t, "render unified continuation", err)
	lines := strings.Split(rendered, "\n")

	handleLines := map[string]int{}
	var cmd1Line, cmd2Line, reportLine string
	for _, line := range lines {
		if !strings.HasPrefix(line, "- ") {
			continue
		}
		for _, h := range []string{"command#10", "command#11"} {
			if strings.Contains(line, "`"+h+"`") {
				handleLines[h]++
			}
		}
		if strings.Contains(line, "`command#10`") {
			cmd1Line = line
		}
		if strings.Contains(line, "`command#11`") {
			cmd2Line = line
		}
		if strings.Contains(line, "report-5") {
			reportLine = line
		}
	}
	for _, h := range []string{"command#10", "command#11"} {
		if handleLines[h] != 1 {
			t.Fatalf("handle %s appeared on %d lines, want 1:\n%s", h, handleLines[h], rendered)
		}
	}
	for _, want := range []string{`"go test ./alpha"`, "0", "passed", "completed", `recall(query="handle:command#10")`} {
		if !strings.Contains(cmd1Line, want) {
			t.Fatalf("cmd-1 line missing %q: %s", want, cmd1Line)
		}
	}
	for _, want := range []string{`"go test ./beta"`, "2", "failed", "stopped", "EXIT_NONZERO", `recall(query="handle:command#11")`} {
		if !strings.Contains(cmd2Line, want) {
			t.Fatalf("cmd-2 line missing %q: %s", want, cmd2Line)
		}
	}
	for _, want := range []string{`"Alpha passed and beta failed."`, recallargs.HistoryCall(recallargs.HistoryRequest{ThroughOrd: 20, MessageID: "report-5", Format: "record"}).String()} {
		if !strings.Contains(reportLine, want) {
			t.Fatalf("report line missing %q: %s", want, reportLine)
		}
	}
	if strings.Contains(reportLine, `query="handle:`) {
		t.Fatalf("source with no handle invented a handle query call: %s", reportLine)
	}

	// Without recall, no line carries a recall call and every line keeps its description.
	withoutRecall, err := RenderContinuation(recallTestCtx(t), record, false, 0)
	testutil.FailErr(t, "render without recall", err)
	if strings.Contains(withoutRecall, "recall(") {
		t.Fatalf("without recall must not render recall calls:\n%s", withoutRecall)
	}
	for _, want := range []string{"`command#10`", `"go test ./alpha"`, "`command#11`", `"go test ./beta"`, `"Alpha passed and beta failed."`} {
		if !strings.Contains(withoutRecall, want) {
			t.Fatalf("without recall lost description %q:\n%s", want, withoutRecall)
		}
	}
}

func TestContinuationSuppressesReacquireWhenRecallUnavailable(t *testing.T) {
	savingsCompactor(t, nil)
	code0 := 0
	record := &messageview.Continuation{
		Format:            messageview.ContinuationFormat,
		ThroughOrd:        12,
		SummaryThroughOrd: 10,
		Window:            32768,
		Reason:            "summarized",
		Summary: messageview.ContinuationSummary{
			Facts:     []messageview.ContinuationSummaryItem{{Text: "Inventory checks passed under Go 1.24."}},
			Completed: []messageview.ContinuationSummaryItem{{Text: "Updated inventory balance check."}},
			Reacquire: []messageview.ContinuationSummaryItem{
				{Text: `Run recall(query="handle:command#10") before retrying the inventory check`},
				{Text: `Run recall(history={"through_ord":12,"message_id":"report-5","format":"record"})`},
			},
		},
		Sources: []messageview.ContinuationSource{
			{
				MessageID: "cmd-1", Ord: 2, Tool: "command", Handles: []string{"command#10"},
				Command: "go test ./inventory",
				Execution: &messageview.ContinuationExecution{
					ExitCode: &code0, SourceVerdict: "passed", ProgramState: "completed",
				},
			},
		},
	}

	withoutRecall, err := RenderContinuation(recallTestCtx(t), messageview.CloneContinuation(record), false, 0)
	testutil.FailErr(t, "render continuation without recall", err)
	if strings.Contains(withoutRecall, "recall") {
		t.Fatalf("no-recall render must suppress Reacquire entries and never mention recall:\n%s", withoutRecall)
	}
	for _, want := range []string{
		"- Inventory checks passed under Go 1.24.",
		"- Updated inventory balance check.",
		"`command#10`",
		`"go test ./inventory"`,
		"passed",
	} {
		if !strings.Contains(withoutRecall, want) {
			t.Fatalf("no-recall render lost expected content %q:\n%s", want, withoutRecall)
		}
	}

	withRecall, err := RenderContinuation(recallTestCtx(t), messageview.CloneContinuation(record), true, 0)
	testutil.FailErr(t, "render continuation with recall", err)
	for _, want := range record.Summary.Reacquire {
		if !strings.Contains(withRecall, want.Text) {
			t.Fatalf("recall-enabled render dropped Reacquire entry %q:\n%s", want.Text, withRecall)
		}
	}
}

func TestContinuationTightBudgetDropsOldestDescriptionsBeforeLines(t *testing.T) {
	savingsCompactor(t, nil)
	code := 0
	var sources []messageview.ContinuationSource
	for i := range 8 {
		ord := int64((i + 1) * 2)
		sources = append(sources, messageview.ContinuationSource{
			MessageID: fmt.Sprintf("cmd-%d", i+1),
			Ord:       ord,
			Tool:      "command",
			Handles:   []string{fmt.Sprintf("command#%d", i+1)},
			Command:   fmt.Sprintf("go test ./pkg-%02d --verbose %s", i+1, strings.Repeat("x", 90)),
			Execution: &messageview.ContinuationExecution{
				ExitCode: &code, SourceVerdict: "passed", ProgramState: "completed",
			},
		})
	}
	record := &messageview.Continuation{
		Format:      messageview.ContinuationFormat,
		ThroughOrd:  20,
		RemovedRows: 8,
		Window:      32768,
		Reason:      "references_only",
		Sources:     sources,
	}

	full, err := RenderContinuation(recallTestCtx(t), messageview.CloneContinuation(record), true, 0)
	testutil.FailErr(t, "render full record", err)
	fullTokens := tokenest.FromUnitCount(len(full), tokenest.DefaultDivisor)

	// Pick a quota below fullTokens that still fits all 8 lines with fewer descriptions.
	tightQuota := fullTokens - 120
	tightRec := messageview.CloneContinuation(record)
	tight, err := RenderContinuation(recallTestCtx(t), tightRec, true, tightQuota)
	testutil.FailErr(t, "render tight budget record", err)
	if tightRec.Level != "detailed" {
		t.Fatalf("tight budget fell back to %s instead of dropping descriptions first", tightRec.Level)
	}
	if got := tokenest.FromUnitCount(len(tight), tokenest.DefaultDivisor); got > tightQuota {
		t.Fatalf("rendered %d tokens, exceeds quota %d", got, tightQuota)
	}

	// All 8 handles remain present, while fewer than 8 carry their command description,
	// and the oldest handles lost their descriptions before the newest ones.
	lineCount, describedCount := 0, 0
	for i := range 8 {
		handle := fmt.Sprintf("`command#%d`", i+1)
		if strings.Contains(tight, handle) {
			lineCount++
		}
		if strings.Contains(tight, fmt.Sprintf("pkg-%02d", i+1)) {
			describedCount++
		}
	}
	if lineCount != 8 {
		t.Fatalf("expected all 8 lines retained before dropping lines, got %d:\n%s", lineCount, tight)
	}
	if describedCount == 0 || describedCount >= 8 {
		t.Fatalf("expected partial description drop (1..7), got %d:\n%s", describedCount, tight)
	}
	if strings.Contains(tight, "pkg-01") {
		t.Fatalf("oldest source description was kept while newer ones were expected to survive:\n%s", tight)
	}
	if !strings.Contains(tight, "pkg-08") {
		t.Fatalf("newest source description was dropped before oldest:\n%s", tight)
	}
}

func TestRecordedContinuationRenderMatrix(t *testing.T) {
	savingsCompactor(t, nil)
	rows := recordedExchange("go test ./inventory", 1)
	rows = append(rows, api.Message{ID: "report", Ord: 3, Role: api.MessageRoleAssistant, Kind: api.MessageKindCompletionReport, Content: "Inventory checks passed."})
	for i := range 24 {
		rows = append(rows, recordedExchange(fmt.Sprintf("go test ./module-%02d # %s", i, strings.Repeat("α", 100)), int64(10+i*2))...)
	}
	prefix := ContextMessagesFromAPI(rows)
	sources, _, err := prepareContinuationSources(prefix)
	testutil.FailErr(t, "prepare recorded-source fixture", err)
	baseline := continuationFor(SessionInfo{}, prefix, compactionSummary{}, sources, ErrNoLiteProvider, prefixGapState{}, DefaultCompactionConfig().MaxContinuationSources)
	for _, tc := range []struct {
		name         string
		level        string
		window, trim int
		quota        int
		recall       bool
		enriched     bool
	}{
		{"detailed", "detailed", 32768, 0, 0, true, true},
		{"compact", "compact", 8192, 0, 0, true, true},
		{"references", "references", 2048, 0, 192, true, true},
		{"zero recorded rows", "detailed", 32768, 0, 0, true, false},
		{"one recorded row", "detailed", 32768, 2, 0, false, false},
		{"over-budget", "compact", 8192, 0, 512, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := messageview.CloneContinuation(baseline)
			record.Window = tc.window
			switch {
			case tc.enriched:
				record.Reason, record.SummaryThroughOrd = "summarized", record.ThroughOrd
				record.Summary.Facts = []messageview.ContinuationSummaryItem{{Text: "Inventory checks passed.", StartOrd: 1, EndOrd: record.ThroughOrd}}
				if tc.level == "references" {
					record.Summary.Facts = append(record.Summary.Facts, messageview.ContinuationSummaryItem{Text: strings.Repeat("Inventory coverage observed in detail. ", 6), StartOrd: 1, EndOrd: record.ThroughOrd})
				}
			case tc.name == "zero recorded rows":
				record.Sources, record.RemovedRows = nil, 0
			case tc.trim > 0:
				record.Sources, record.RemovedRows = record.Sources[:tc.trim], tc.trim
			}
			first, err := RenderContinuation(recallTestCtx(t), record, tc.recall, tc.quota)
			testutil.FailErr(t, "render continuation matrix", err)
			if record.Level != tc.level {
				t.Fatalf("wanted %s, rendered %s", tc.level, record.Level)
			}
			if tc.quota > 0 && tokenest.FromUnitCount(len(first), tokenest.DefaultDivisor) > tc.quota {
				t.Fatalf("record uses %d bytes for a %d-token quota", len(first), tc.quota)
			}
			if !tc.recall && strings.Contains(first, "recall(") {
				t.Fatalf("without recall leaked call: %s", first)
			}
			if tc.name == "over-budget" {
				// Compact level keeps 4 lines out of the total removed rows and counts the rest.
				wantOmitted := max(record.RemovedRows, len(record.Sources)) - 4
				if !strings.Contains(first, fmt.Sprintf("%d.", wantOmitted)) {
					t.Fatalf("missing omitted count %d:\n%s", wantOmitted, first)
				}
			}
			t.Log(first)
		})
	}
}

func TestSynthesisAppendsAcceptedPageFacts(t *testing.T) {
	calls := 0
	c := savingsCompactor(t, continuationTestSummarizer(func(_ context.Context, _, input string, _ int) (string, error) {
		calls++
		if calls == 1 {
			return llmtest.SummaryJSON("Observation from the first page.")
		}
		if !strings.Contains(input, "Observation from the first page.") {
			t.Error("second page lacked its earlier context")
		}
		return llmtest.SummaryJSON("Second page observation.")
	}))
	c.cfg.SummaryInputTokens = 900
	c.cfg.SummaryMessageTokens = 500
	rows := []api.Message{
		{ID: "one", Ord: 1, Role: api.MessageRoleAssistant, Content: strings.Repeat("Recorded first observation. ", 60)},
		{ID: "two", Ord: 2, Role: api.MessageRoleAssistant, Content: strings.Repeat("Recorded second observation. ", 60)},
	}
	baseline := &messageview.Continuation{ThroughOrd: 2, Sources: []messageview.ContinuationSource{
		{MessageID: "one", Ord: 1, Disposition: messageview.ContinuationSourceReference},
		{MessageID: "two", Ord: 2, Disposition: messageview.ContinuationSourceReference},
	}}
	accepted, err := c.EnrichContinuation(t.Context(), SessionInfo{}, rows, baseline, nil)
	testutil.FailErr(t, "synthesize two nonoverlapping pages", err)
	wantTexts := []string{"Observation from the first page.", "Second page observation."}
	if calls != 2 || accepted.SummaryThroughOrd != 2 || !reflect.DeepEqual(summaryItemTexts(accepted.Summary.Facts), wantTexts) ||
		accepted.Summary.Facts[0].StartOrd != 1 || accepted.Summary.Facts[1].EndOrd != 2 {
		t.Fatalf("calls = %d, accepted = %+v", calls, accepted)
	}
	want := accepted.Summary.Facts
	list := appendSummaryItems(
		append(append([]messageview.ContinuationSummaryItem(nil), want...), want[0]),
		[]messageview.ContinuationSummaryItem{
			{Text: want[1].Text, StartOrd: 3, EndOrd: 4},
			{Text: "Third page observation.", StartOrd: 3, EndOrd: 4},
			{Text: "Beyond the cap.", StartOrd: 3, EndOrd: 4},
		},
		3,
	)
	wantTail := []messageview.ContinuationSummaryItem{
		{Text: want[1].Text, StartOrd: 3, EndOrd: 4},
		{Text: "Third page observation.", StartOrd: 3, EndOrd: 4},
		{Text: "Beyond the cap.", StartOrd: 3, EndOrd: 4},
	}
	if !reflect.DeepEqual(list, wantTail) {
		t.Fatalf("bounded append did not keep newest observations: got %+v, want %+v", list, wantTail)
	}
	if prior := synthesisContext(accepted, 1); prior != nil {
		t.Fatal("context bounding left an oversized prior summary")
	}
}
