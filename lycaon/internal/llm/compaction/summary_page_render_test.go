package compaction

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tokenest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSummaryPagesPropertyReconstructEscapedAndOversizedRows(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	rng := rand.New(rand.NewPCG(42, 99))
	alphabet := []string{`"`, `\`, `\n`, "\n", `{`, `}`, `\"nested\"`, `a=b`, `αβγ`, `{"k":"v\\x"}`, `text `}

	genText := func(n int) string {
		var b strings.Builder
		b.WriteByte('S')
		for range n {
			b.WriteString(alphabet[rng.IntN(len(alphabet))])
		}
		b.WriteByte('E')
		return b.String()
	}

	var rows []ContextMessage
	suppliedText := make(map[string]string)
	for i := range 24 {
		id := fmt.Sprintf("msg-%02d", i)
		ord := int64(100 + i)
		msg := ContextMessage{
			ID:              id,
			Ord:             ord,
			EvidenceHandles: []string{fmt.Sprintf("ev#%d", i)},
		}
		switch i % 4 {
		case 0:
			// Empty text with oversized tool-call arguments several times page width.
			msg.Role = "assistant"
			msg.ToolCalls = []api.ToolCall{{
				ID:   fmt.Sprintf("call-%d", i),
				Name: "command",
				Args: map[string]any{"program": genText(450)},
			}}
		case 1:
			// Assistant with text + nested JSON call arguments.
			msg.Role = "assistant"
			msg.Content = genText(40)
			msg.ToolCalls = []api.ToolCall{{
				ID:   fmt.Sprintf("call-%d", i),
				Name: "edit",
				Args: map[string]any{"body": genText(60), "nested": map[string]any{"q": `"quoted\path"`}},
			}}
		case 2:
			// Tool result containing raw JSON, quotes, backslashes, newlines.
			msg.Role = "tool"
			msg.ToolName = "command"
			msg.ToolCallID = fmt.Sprintf("call-%d", i-1)
			msg.Content = fmt.Sprintf(`{"out":%q,"lines":"a\nb\nc"}`+"\n"+genText(80), genText(30))
		case 3:
			// Plain user row with quotes, backslashes, newlines.
			msg.Role = "user"
			msg.Content = genText(70)
		}
		suppliedText[id] = msg.Content
		rows = append(rows, msg)
	}

	_, prepared, err := prepareContinuationSources(rows)
	testutil.FailErr(t, "prepare property rows", err)

	const (
		pageBudget    = 512
		messageBudget = 64
	)
	cursor := summaryPageCursor{partNumber: 1}
	reconstructed := make([]string, len(rows))
	seenPart := make([]int, len(rows))
	lastMore := make([]bool, len(rows))
	pages := 0
	for cursor.rowIndex < len(prepared) {
		prev := cursor
		page, err := buildCompactionPage(t.Context(), SessionInfo{ID: "prop"}, prepared, cursor, pageBudget, messageBudget)
		testutil.FailErr(t, fmt.Sprintf("build page %d", pages), err)
		pages++
		if tokenest.EstimateDefault(page.Text) > pageBudget {
			t.Fatalf("page %d exceeded budget: %d > %d", pages, tokenest.EstimateDefault(page.Text), pageBudget)
		}
		if len(page.Parts) == 0 || page.NextCursor == prev {
			t.Fatalf("page %d made no forward progress", pages)
		}
		for _, part := range page.Parts {
			if part.RowIndex < 0 || part.RowIndex >= len(rows) {
				t.Fatalf("page %d invalid row index %d", pages, part.RowIndex)
			}
			wantRow := rows[part.RowIndex]
			if part.MessageID != wantRow.ID || part.Ord != wantRow.Ord {
				t.Fatalf("row %d identity = (%q, %d), want (%q, %d)", part.RowIndex, part.MessageID, part.Ord, wantRow.ID, wantRow.Ord)
			}
			seenPart[part.RowIndex]++
			if part.Part != seenPart[part.RowIndex] {
				t.Fatalf("row %s part = %d, want %d", wantRow.ID, part.Part, seenPart[part.RowIndex])
			}
			if !strings.Contains(page.Text, wantRow.ID) || !strings.Contains(page.Text, strconv.FormatInt(wantRow.Ord, 10)) {
				t.Fatalf("page %d omitted identity values for row %d (%s, %d)", pages, part.RowIndex, wantRow.ID, wantRow.Ord)
			}
			if !strings.Contains(page.Text, part.Payload) {
				t.Fatalf("page %d altered payload bytes for %s#%d", pages, wantRow.ID, part.Part)
			}
			reconstructed[part.RowIndex] += part.Payload
			lastMore[part.RowIndex] = part.More
		}
		cursor = page.NextCursor
	}
	for i, row := range rows {
		if seenPart[i] == 0 {
			t.Fatalf("row %d (%s) was never emitted", i, row.ID)
		}
		if lastMore[i] {
			t.Fatalf("row %d (%s) ended with more=true", i, row.ID)
		}
		got := reconstructed[i]
		if suppliedText[row.ID] != "" && !strings.Contains(got, suppliedText[row.ID]) {
			t.Fatalf("row %d (%s) lost verbatim supplied text", i, row.ID)
		}
		for _, call := range row.ToolCalls {
			line := findToolCallLine(t, got, call.ID, call.Name)
			_, rawArgs, ok := strings.Cut(line, " arguments=")
			if !ok {
				t.Fatalf("row %d (%s) call %s missing arguments JSON", i, row.ID, call.ID)
			}
			var decoded map[string]any
			testutil.FailErr(t, fmt.Sprintf("decode reconstructed args row %d call %s", i, call.ID), json.Unmarshal([]byte(rawArgs), &decoded))
			if !reflect.DeepEqual(decoded, call.Args) {
				t.Fatalf("row %d (%s) call %s args mismatch:\ngot:  %#v\nwant: %#v", i, row.ID, call.ID, decoded, call.Args)
			}
		}
		if row.Content == "" && seenPart[i] < 2 {
			t.Fatalf("oversized empty-text row %s did not split across parts (parts=%d)", row.ID, seenPart[i])
		}
	}
}

func findToolCallLine(t *testing.T, payload, callID, callName string) string {
	t.Helper()
	for _, line := range strings.Split(payload, "\n") {
		if strings.Contains(line, callID) && strings.Contains(line, callName) && strings.Contains(line, "arguments=") {
			return line
		}
	}
	t.Fatalf("reconstructed payload missing tool call (%s, %s)", callID, callName)
	return ""
}

func TestSummaryPagesPreserveArgumentFactsAcrossSplit(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	cases := []struct {
		name      string
		ref       *api.ChatContentReference
		truncated bool
		malformed bool
	}{
		{"spilled_only", &api.ChatContentReference{Field: "arguments", ToolCallID: "c1", SHA256: "sha-spilled", TotalRunes: 9000, SizeBytes: 9000, Rows: 10}, false, false},
		{"truncated_only", nil, true, false},
		{"malformed_only", nil, false, true},
		{"all_three", &api.ChatContentReference{Field: "arguments", ToolCallID: "c4", SHA256: "sha-all", TotalRunes: 12000, SizeBytes: 12000, Rows: 20}, true, true},
	}
	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg := ContextMessage{
				ID:   fmt.Sprintf("call-%d", idx),
				Ord:  int64(idx + 1),
				Role: "assistant",
				ToolCalls: []api.ToolCall{{
					ID:            fmt.Sprintf("c%d", idx+1),
					Name:          "command",
					Args:          map[string]any{"program": strings.Repeat("echo line\n", 120)},
					ArgsRef:       tc.ref,
					ArgsTruncated: tc.truncated,
					ArgsMalformed: tc.malformed,
				}},
			}
			_, prepared, err := prepareContinuationSources([]ContextMessage{msg})
			testutil.FailErr(t, "prepare split call", err)
			cursor := summaryPageCursor{partNumber: 1}
			var combined strings.Builder
			parts := 0
			for cursor.rowIndex < len(prepared) {
				page, err := buildCompactionPage(t.Context(), SessionInfo{}, prepared, cursor, 512, 32)
				testutil.FailErr(t, "build split call page", err)
				for _, part := range page.Parts {
					combined.WriteString(part.Payload)
					parts++
				}
				cursor = page.NextCursor
			}
			if parts < 3 {
				t.Fatalf("expected multi-part split, got %d parts", parts)
			}
			got := combined.String()
			if tc.ref != nil {
				if !strings.Contains(got, tc.ref.SHA256) || !strings.Contains(got, tc.ref.ToolCallID) {
					t.Fatalf("spilled reference lost across split: %q", got)
				}
			}
			if strings.Contains(got, "arguments_truncated=true") != tc.truncated {
				t.Fatalf("arguments_truncated presence != %t", tc.truncated)
			}
			if strings.Contains(got, "arguments_malformed=true") != tc.malformed {
				t.Fatalf("arguments_malformed presence != %t", tc.malformed)
			}
		})
	}
}

func TestSummaryPagesCutToTightRemaindersAndRetryBudget(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	const messageBudget = 64
	row := ContextMessage{
		ID:      "tight-row",
		Ord:     7,
		Role:    "tool",
		Content: strings.Repeat("0123456789abcdef", 12), // 192 runes = 48 tokens (fits messageBudget)
	}
	expectedPayload, err := sourcePayload(row)
	testutil.FailErr(t, "compute tight payload", err)
	_, prepared, err := prepareContinuationSources([]ContextMessage{row})
	testutil.FailErr(t, "prepare tight row", err)

	info := SessionInfo{ID: "tight", CurrentRequest: &api.Message{Role: api.MessageRoleUser, Content: "Check build status."}}
	baseText, err := renderCompactionUserPrompt(t.Context(), info, nil)
	testutil.FailErr(t, "measure base prompt", err)
	baseRunes := utf8.RuneCountInString(baseText)
	headerRunes, err := measurePartOverhead(t.Context(), info, baseRunes, summaryPagePart{
		MessageID: row.ID,
		Ord:       row.Ord,
		Part:      1,
		More:      true,
		Role:      row.Role,
		Origin:    prepared[0].origin,
		Authority: prepared[0].authority,
		TrustTier: prepared[0].trustTier,
	})
	testutil.FailErr(t, "measure part header overhead", err)
	baseHeaderTokens := (baseRunes + headerRunes + tokenest.DefaultDivisor - 1) / tokenest.DefaultDivisor

	// Below minimum slice must refuse the page.
	if _, err := buildCompactionPage(t.Context(), info, prepared, summaryPageCursor{partNumber: 1}, baseHeaderTokens, messageBudget); err == nil {
		t.Fatalf("expected refusal when remainder is below minimum slice (budget=%d)", baseHeaderTokens)
	}

	// Range remainders from minimum slice (1 token) up to messageBudget.
	for remainderTokens := 1; remainderTokens <= messageBudget; remainderTokens += 3 {
		pageBudget := baseHeaderTokens + remainderTokens
		cursor := summaryPageCursor{partNumber: 1}
		var combined strings.Builder
		pages := 0
		for cursor.rowIndex < len(prepared) {
			prev := cursor
			page, err := buildCompactionPage(t.Context(), info, prepared, cursor, pageBudget, messageBudget)
			if err != nil && remainderTokens == 1 && pages >= 9 {
				// Crossing from 1-digit to 2-digit part numbers adds 1 header rune,
				// which can drop a 1-token remainder below minSummarySliceRunes.
				break
			}
			testutil.FailErr(t, fmt.Sprintf("remainder=%d page=%d", remainderTokens, pages), err)
			if tokenest.EstimateDefault(page.Text) > pageBudget {
				t.Fatalf("remainder=%d page=%d exceeded budget: %d > %d", remainderTokens, pages, tokenest.EstimateDefault(page.Text), pageBudget)
			}
			if len(page.Parts) == 0 || page.NextCursor == prev {
				t.Fatalf("remainder=%d page=%d stalled", remainderTokens, pages)
			}
			for _, part := range page.Parts {
				combined.WriteString(part.Payload)
			}
			cursor = page.NextCursor
			pages++
		}
		if cursor.rowIndex == len(prepared) && combined.String() != expectedPayload {
			t.Fatalf("remainder=%d lost payload bytes: got len=%d want len=%d", remainderTokens, combined.Len(), len(expectedPayload))
		}
		if remainderTokens > 1 && cursor.rowIndex != len(prepared) {
			t.Fatalf("remainder=%d did not finish row", remainderTokens)
		}
		if remainderTokens < tokenest.EstimateDefault(row.Content) && pages < 2 {
			t.Fatalf("remainder=%d did not split row across pages", remainderTokens)
		}
	}

	// Smaller retry budget cuts smaller parts and succeeds.
	cfg := testCompactionConfig()
	cfg.SummaryInputTokens = (baseHeaderTokens + 96) * 2
	cfg.SummaryRetryInputTokens = baseHeaderTokens + 40
	cfg.SummaryMessageTokens = 96
	cfg.ChunkMaxPerPass = 8
	summarizer := &retryOnceSummarizer{failCall: 1}
	_, sources, _, err := NewSimpleCompactor(cfg, summarizer).summarizePrefix(t.Context(), info, []ContextMessage{row}, nil)
	testutil.FailErr(t, "retry with smaller budget", err)
	if len(summarizer.prompts) < 2 {
		t.Fatalf("expected retry, got %d calls", len(summarizer.prompts))
	}
	if got := tokenest.EstimateDefault(summarizer.prompts[1]); got > cfg.SummaryRetryInputTokens {
		t.Fatalf("retry prompt %d exceeded retry budget %d", got, cfg.SummaryRetryInputTokens)
	}
	if sources[0].Disposition != "summary_and_reference" {
		t.Fatalf("source disposition = %s, want summary_and_reference", sources[0].Disposition)
	}
}

type retryOnceSummarizer struct {
	failCall int
	prompts  []string
}

func (s *retryOnceSummarizer) Summarize(_ context.Context, _, userPrompt string, _ int) (string, error) {
	s.prompts = append(s.prompts, userPrompt)
	if len(s.prompts) == s.failCall {
		return `{"facts":["truncated`, nil
	}
	return fmt.Sprintf(`{"facts":["observed-%d"],"completed":[],"reacquire":[]}`, len(s.prompts)), nil
}

func countOrderedHandlePrefix(text string, handles []string) int {
	pos := 0
	kept := 0
	for _, h := range handles {
		idx := strings.Index(text[pos:], h)
		if idx < 0 {
			break
		}
		pos += idx + len(h)
		kept++
	}
	return kept
}

func TestSummaryPagesBoundEvidenceHandlesToHalfPartWidth(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	handles := make([]string, 20)
	for i := range handles {
		handles[i] = fmt.Sprintf("command#%03d-handle", i+1)
	}
	row := ContextMessage{
		ID:              "many-handles",
		Ord:             12,
		Role:            "tool",
		ToolName:        "command",
		ToolCallID:      "call-12",
		Content:         strings.Repeat("output line\n", 60),
		EvidenceHandles: handles,
	}
	_, prepared, err := prepareContinuationSources([]ContextMessage{row})
	testutil.FailErr(t, "prepare handles row", err)

	const messageBudget = 32 // 128 runes -> half width = 64 runes
	page, err := buildCompactionPage(t.Context(), SessionInfo{}, prepared, summaryPageCursor{partNumber: 1}, 1024, messageBudget)
	testutil.FailErr(t, "build handles page", err)
	if len(page.Parts) < 2 {
		t.Fatalf("expected split parts, got %d", len(page.Parts))
	}
	halfWidth := messageBudget * tokenest.DefaultDivisor / 2
	for i, part := range page.Parts {
		if utf8.RuneCountInString(part.HandlesText) > halfWidth {
			t.Fatalf("part %d handles exceeded half width: %d > %d (%q)", i, utf8.RuneCountInString(part.HandlesText), halfWidth, part.HandlesText)
		}
		kept := countOrderedHandlePrefix(part.HandlesText, handles)
		if kept <= 0 || kept >= len(handles) {
			t.Fatalf("part %d expected partial ordered handle prefix, got kept=%d of %d in %q", i, kept, len(handles), part.HandlesText)
		}
		for _, omitted := range handles[kept:] {
			if strings.Contains(part.HandlesText, omitted) {
				t.Fatalf("part %d leaked handle %q beyond prefix %d in %q", i, omitted, kept, part.HandlesText)
			}
		}
	}

	// Single handle longer than half width -> omitted from the part while staying within budget.
	longHandle := strings.Repeat("h", 100)
	longHandleRow := ContextMessage{
		ID:              "one-long-handle",
		Ord:             13,
		Role:            "tool",
		Content:         "short body",
		EvidenceHandles: []string{longHandle},
	}
	_, preparedLong, err := prepareContinuationSources([]ContextMessage{longHandleRow})
	testutil.FailErr(t, "prepare long handle row", err)
	longPage, err := buildCompactionPage(t.Context(), SessionInfo{}, preparedLong, summaryPageCursor{partNumber: 1}, 1024, messageBudget)
	testutil.FailErr(t, "build long handle page", err)
	if len(longPage.Parts) != 1 {
		t.Fatalf("long handle parts = %d, want 1", len(longPage.Parts))
	}
	longHandlesText := longPage.Parts[0].HandlesText
	if longHandlesText == "" || utf8.RuneCountInString(longHandlesText) > halfWidth || strings.Contains(longHandlesText, longHandle) {
		t.Fatalf("long handle part HandlesText = %q, want non-empty bounded omission indicator without oversized handle", longHandlesText)
	}
}

func TestSummaryPagesOversizedMiddleRowConsumedInOrderAndRespectsCallLimit(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	rows := []ContextMessage{
		{ID: "r1", Ord: 1, Role: "user", Content: "first request"},
		{ID: "r2", Ord: 2, Role: "assistant", Content: "running command"},
		{ID: "r3-big", Ord: 3, Role: "assistant", ToolCalls: []api.ToolCall{{
			ID:   "call-big",
			Name: "command",
			Args: map[string]any{"program": strings.Repeat("echo step-output\n", 300)},
		}}},
		{ID: "r4", Ord: 4, Role: "tool", ToolName: "command", ToolCallID: "call-big", Content: "command succeeded"},
		{ID: "r5", Ord: 5, Role: "assistant", Content: "final answer"},
	}

	// Within call limit: every row consumed in order, none skipped.
	cfg := testCompactionConfig()
	cfg.SummaryInputTokens = 640
	cfg.SummaryRetryInputTokens = 480
	cfg.SummaryMessageTokens = 64
	cfg.ChunkMaxPerPass = 16
	fullSum := &retryOnceSummarizer{}
	_, sources, _, err := NewSimpleCompactor(cfg, fullSum).summarizePrefix(t.Context(), SessionInfo{ID: "order"}, rows, nil)
	testutil.FailErr(t, "summarize full sequence", err)
	if len(fullSum.prompts) < 2 {
		t.Fatalf("expected multiple calls for oversized middle row, got %d", len(fullSum.prompts))
	}
	for _, src := range sources {
		if src.Disposition != "summary_and_reference" {
			t.Fatalf("row %s disposition = %s, want summary_and_reference", src.MessageID, src.Disposition)
		}
	}
	// Verify order: r1 appears before r3-big, and r3-big finishes before r4/r5 appear.
	allPrompts := strings.Join(fullSum.prompts, "\n---PAGE---\n")
	i1 := strings.Index(allPrompts, "message_id=r1 ")
	i2 := strings.Index(allPrompts, "message_id=r2 ")
	i3 := strings.Index(allPrompts, "message_id=r3-big ")
	i4 := strings.Index(allPrompts, "message_id=r4 ")
	i5 := strings.Index(allPrompts, "message_id=r5 ")
	if !(i1 >= 0 && i1 < i2 && i2 < i3 && i3 < i4 && i4 < i5) {
		t.Fatalf("rows consumed out of order: indices=%d,%d,%d,%d,%d", i1, i2, i3, i4, i5)
	}

	// Beyond call limit: stop at ChunkMaxPerPass, remaining rows stay "reference".
	cfgLimited := cfg
	cfgLimited.ChunkMaxPerPass = 1
	limitedSum := &retryOnceSummarizer{}
	_, limitedSources, _, err := NewSimpleCompactor(cfgLimited, limitedSum).summarizePrefix(t.Context(), SessionInfo{ID: "limit"}, rows, nil)
	if err == nil {
		t.Fatal("expected work budget exhausted error")
	}
	if len(limitedSum.prompts) != 1 {
		t.Fatalf("calls = %d, want 1", len(limitedSum.prompts))
	}
	if limitedSources[0].Disposition != "summary_and_reference" ||
		limitedSources[1].Disposition != "summary_and_reference" ||
		limitedSources[2].Disposition != "partial_summary_and_reference" ||
		limitedSources[3].Disposition != "reference" ||
		limitedSources[4].Disposition != "reference" {
		t.Fatalf("unexpected dispositions under call limit: %+v", limitedSources)
	}
}

func TestSummaryPagesMoreTrueFitsTightOneRuneBoundary(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	row := ContextMessage{
		ID:      "boundary-row",
		Ord:     9,
		Role:    "tool",
		Content: "0123456789abcdefghij", // 20 runes
	}
	_, prepared, err := prepareContinuationSources([]ContextMessage{row})
	testutil.FailErr(t, "prepare boundary row", err)

	// Tune CurrentRequest padding so maxRunes - (baseRunes + overheadMoreFalse) == minSummarySliceRunes - 1
	// and maxRunes - (baseRunes + overheadMoreTrue) == minSummarySliceRunes.
	var (
		tunedInfo  SessionInfo
		pageBudget int
		found      bool
	)
	for pad := range tokenest.DefaultDivisor {
		info := SessionInfo{
			ID:             "boundary",
			CurrentRequest: &api.Message{Role: api.MessageRoleUser, Content: "pad-" + strings.Repeat("x", pad)},
		}
		baseText, err := renderCompactionUserPrompt(t.Context(), info, nil)
		testutil.FailErr(t, "render base prompt", err)
		baseRunes := utf8.RuneCountInString(baseText)
		probe := summaryPagePart{
			MessageID: row.ID,
			Ord:       row.Ord,
			Part:      1,
			Role:      row.Role,
			Origin:    prepared[0].origin,
			Authority: prepared[0].authority,
			TrustTier: prepared[0].trustTier,
		}
		probe.More = false
		overheadFalse, err := measurePartOverhead(t.Context(), info, baseRunes, probe)
		testutil.FailErr(t, "measure more=false overhead", err)
		probe.More = true
		overheadTrue, err := measurePartOverhead(t.Context(), info, baseRunes, probe)
		testutil.FailErr(t, "measure more=true overhead", err)
		if overheadFalse != overheadTrue+1 {
			t.Fatalf("expected more=false (%d) to be 1 rune longer than more=true (%d)", overheadFalse, overheadTrue)
		}
		targetRunes := baseRunes + overheadTrue + minSummarySliceRunes
		if targetRunes%tokenest.DefaultDivisor == 0 {
			tunedInfo = info
			pageBudget = targetRunes / tokenest.DefaultDivisor
			found = true
			break
		}
	}
	if !found {
		t.Fatal("failed to construct exact 1-rune more=true/more=false boundary")
	}

	page1, err := buildCompactionPage(t.Context(), tunedInfo, prepared, summaryPageCursor{partNumber: 1}, pageBudget, 64)
	testutil.FailErr(t, "build page at exact more=true boundary", err)
	if tokenest.EstimateDefault(page1.Text) > pageBudget {
		t.Fatalf("page1 exceeded budget: %d > %d", tokenest.EstimateDefault(page1.Text), pageBudget)
	}
	if len(page1.Parts) != 1 || !page1.Parts[0].More || utf8.RuneCountInString(page1.Parts[0].Payload) != minSummarySliceRunes {
		t.Fatalf("unexpected boundary part: %+v", page1.Parts)
	}

	// Continue paging with the same tight budget to verify full byte-for-byte reconstruction.
	var combined strings.Builder
	combined.WriteString(page1.Parts[0].Payload)
	cursor := page1.NextCursor
	for cursor.rowIndex < len(prepared) {
		prev := cursor
		page, err := buildCompactionPage(t.Context(), tunedInfo, prepared, cursor, pageBudget, 64)
		testutil.FailErr(t, "build follow-up boundary page", err)
		if tokenest.EstimateDefault(page.Text) > pageBudget || page.NextCursor == prev {
			t.Fatalf("follow-up boundary page stalled or exceeded budget")
		}
		for _, part := range page.Parts {
			combined.WriteString(part.Payload)
		}
		cursor = page.NextCursor
	}
	expectedPayload, err := sourcePayload(row)
	testutil.FailErr(t, "compute boundary payload", err)
	if combined.String() != expectedPayload || !strings.Contains(combined.String(), row.Content) {
		t.Fatalf("reconstructed = %q, want %q", combined.String(), expectedPayload)
	}
}

func TestFormatEvidenceHandlesLinearStrictLimitAndTightProgress(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	handles := make([]string, 250)
	for i := range handles {
		handles[i] = fmt.Sprintf("h#%04d", i+1)
	}
	prevKept := 0
	for _, limit := range []int{0, 1, 2, 3, 4, 5, 8, 10, 12, 16, 24, 48, 128, 5000} {
		formatted := formatEvidenceHandles(handles, limit)
		if utf8.RuneCountInString(formatted) > limit {
			t.Fatalf("limit=%d exceeded: len=%d (%q)", limit, utf8.RuneCountInString(formatted), formatted)
		}
		kept := countOrderedHandlePrefix(formatted, handles)
		if kept < prevKept {
			t.Fatalf("limit=%d kept %d handles, regressed below prior %d (%q)", limit, kept, prevKept, formatted)
		}
		for _, omitted := range handles[kept:] {
			if strings.Contains(formatted, omitted) {
				t.Fatalf("limit=%d leaked handle %q beyond prefix %d (%q)", limit, omitted, kept, formatted)
			}
		}
		if limit == 5000 && kept != len(handles) {
			t.Fatalf("limit=%d kept %d of %d handles", limit, kept, len(handles))
		}
		prevKept = kept
	}

	// Tight page with many handles where half-part width is smaller than "+N omitted": must still advance.
	row := ContextMessage{
		ID:              "tight-handles",
		Ord:             15,
		Role:            "tool",
		Content:         strings.Repeat("abcdefgh", 8),
		EvidenceHandles: handles,
	}
	_, prepared, err := prepareContinuationSources([]ContextMessage{row})
	testutil.FailErr(t, "prepare tight handles row", err)
	info := SessionInfo{ID: "tight-handles"}
	baseText, err := renderCompactionUserPrompt(t.Context(), info, nil)
	testutil.FailErr(t, "render base prompt", err)
	baseRunes := utf8.RuneCountInString(baseText)
	headerNoHandles, err := measurePartOverhead(t.Context(), info, baseRunes, summaryPagePart{
		MessageID: row.ID,
		Ord:       row.Ord,
		Part:      1,
		More:      true,
		Role:      row.Role,
		Origin:    prepared[0].origin,
		Authority: prepared[0].authority,
		TrustTier: prepared[0].trustTier,
	})
	testutil.FailErr(t, "measure tight handles header", err)
	// Leave only ~6 tokens after headerNoHandles: smaller than the handles key + "+250 omitted",
	// yet larger than minSummarySliceRunes.
	pageBudget := (baseRunes+headerNoHandles+tokenest.DefaultDivisor-1)/tokenest.DefaultDivisor + 6
	cursor := summaryPageCursor{partNumber: 1}
	var combined strings.Builder
	for cursor.rowIndex < len(prepared) {
		prev := cursor
		page, err := buildCompactionPage(t.Context(), info, prepared, cursor, pageBudget, 32)
		testutil.FailErr(t, "build tight handles page", err)
		if tokenest.EstimateDefault(page.Text) > pageBudget || len(page.Parts) == 0 || page.NextCursor == prev {
			t.Fatalf("tight handles page stalled or exceeded budget")
		}
		for _, part := range page.Parts {
			combined.WriteString(part.Payload)
		}
		cursor = page.NextCursor
	}
	expectedPayload, err := sourcePayload(row)
	testutil.FailErr(t, "compute tight handles payload", err)
	if combined.String() != expectedPayload || !strings.Contains(combined.String(), row.Content) {
		t.Fatalf("tight handles reconstructed = %q, want %q", combined.String(), expectedPayload)
	}
}

func TestSummaryPagesBoundAndSanitizeResultHeaderLinkage(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	longTool := "provider_tool_" + strings.Repeat("t", 400)
	longCallID := "provider_call_" + strings.Repeat("c", 1600)
	newlineTool := "tool\nwith\r\tcontrols"
	newlineCallID := "call\nline2\r\tmore"

	cases := []struct {
		name      string
		toolName  string
		callID    string
		expectAlt bool
	}{
		{"clean_short", "command", "call-42", false},
		{"oversized_provider_ids", longTool, longCallID, true},
		{"newline_and_control_ids", newlineTool, newlineCallID, true},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg := ContextMessage{
				ID:         fmt.Sprintf("res-%d", idx),
				Ord:        int64(20 + idx),
				Role:       "tool",
				ToolName:   tc.toolName,
				ToolCallID: tc.callID,
				Content:    "verbatim result body",
			}
			expectedPayload, err := sourcePayload(msg)
			testutil.FailErr(t, "build expected payload", err)
			if strings.Contains(expectedPayload, "result_linkage") != tc.expectAlt {
				t.Fatalf("result_linkage presence != %t in %q", tc.expectAlt, expectedPayload)
			}

			_, prepared, err := prepareContinuationSources([]ContextMessage{msg})
			testutil.FailErr(t, "prepare result linkage row", err)

			cursor := summaryPageCursor{partNumber: 1}
			var combined strings.Builder
			for cursor.rowIndex < len(prepared) {
				prev := cursor
				page, err := buildCompactionPage(t.Context(), SessionInfo{ID: "linkage"}, prepared, cursor, 512, 64)
				testutil.FailErr(t, "build linkage page", err)
				if tokenest.EstimateDefault(page.Text) > 512 || len(page.Parts) == 0 || page.NextCursor == prev {
					t.Fatalf("linkage page stalled or exceeded budget")
				}
				for _, part := range page.Parts {
					if utf8.RuneCountInString(part.ResultTool) > maxHeaderIdentRunes || utf8.RuneCountInString(part.ResultCallID) > maxHeaderIdentRunes {
						t.Fatalf("header linkage exceeded %d runes: tool=%d call=%d",
							maxHeaderIdentRunes, utf8.RuneCountInString(part.ResultTool), utf8.RuneCountInString(part.ResultCallID))
					}
					if strings.ContainsAny(part.ResultTool, "\r\n\t") || strings.ContainsAny(part.ResultCallID, "\r\n\t") {
						t.Fatalf("header linkage kept control chars: tool=%q call=%q", part.ResultTool, part.ResultCallID)
					}
					combined.WriteString(part.Payload)
				}
				cursor = page.NextCursor
			}
			if combined.String() != expectedPayload {
				t.Fatalf("reconstructed payload mismatch: got len=%d want len=%d", combined.Len(), len(expectedPayload))
			}
			if !strings.Contains(combined.String(), msg.Content) {
				t.Fatal("lost verbatim result body")
			}
			if tc.expectAlt {
				wantToolJSON, err := marshalCompactJSON(tc.toolName)
				testutil.FailErr(t, "encode toolName", err)
				wantCallJSON, err := marshalCompactJSON(tc.callID)
				testutil.FailErr(t, "encode callID", err)
				if !strings.Contains(combined.String(), wantToolJSON) || !strings.Contains(combined.String(), wantCallJSON) {
					t.Fatal("full provider linkage lost from splittable payload")
				}
			}
		})
	}
}

func TestSummaryPagesMonotonicAcrossOneRuneHandleBoundary(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	row := ContextMessage{
		ID:              "mono-handle",
		Ord:             30,
		Role:            "tool",
		Content:         strings.Repeat("payload-segment-", 12),
		EvidenceHandles: []string{strings.Repeat("h", 60)},
	}
	_, prepared, err := prepareContinuationSources([]ContextMessage{row})
	testutil.FailErr(t, "prepare monotonic handle row", err)

	// Measure base + header (without handles) at pad=0 so we can pick a pageBudget
	// that sweeps across S < minSummarySliceRunes, S == minSummarySliceRunes,
	// the handle-key cliff zone, and into where the omitted marker fits.
	baseInfo := SessionInfo{
		ID:             "mono",
		CurrentRequest: &api.Message{Role: api.MessageRoleUser, Content: "req"},
	}
	baseText, err := renderCompactionUserPrompt(t.Context(), baseInfo, nil)
	testutil.FailErr(t, "render base prompt", err)
	baseRunes := utf8.RuneCountInString(baseText)
	headerNoHandles, err := measurePartOverhead(t.Context(), baseInfo, baseRunes, summaryPagePart{
		MessageID: row.ID,
		Ord:       row.Ord,
		Part:      1,
		More:      true,
		Role:      row.Role,
		Origin:    prepared[0].origin,
		Authority: prepared[0].authority,
		TrustTier: prepared[0].trustTier,
	})
	testutil.FailErr(t, "measure header overhead", err)

	// At pad=0, leave ~44 runes after headerNoHandles; sweeping pad from 48 down to 0
	// walks available space 1 rune at a time from -4 runes up to +44 runes.
	pageBudget := (baseRunes + headerNoHandles + 44 + tokenest.DefaultDivisor - 1) / tokenest.DefaultDivisor
	everAccepted := false
	sawHandleMarker := false
	for pad := 48; pad >= 0; pad-- {
		info := SessionInfo{
			ID:             "mono",
			CurrentRequest: &api.Message{Role: api.MessageRoleUser, Content: "req" + strings.Repeat("p", pad)},
		}
		page, err := buildCompactionPage(t.Context(), info, prepared, summaryPageCursor{partNumber: 1}, pageBudget, 64)
		if err != nil {
			if everAccepted {
				t.Fatalf("non-monotonic refusal at pad=%d after an earlier tighter budget succeeded: %v", pad, err)
			}
			continue
		}
		everAccepted = true
		if tokenest.EstimateDefault(page.Text) > pageBudget {
			t.Fatalf("pad=%d exceeded budget: %d > %d", pad, tokenest.EstimateDefault(page.Text), pageBudget)
		}
		if len(page.Parts) == 0 || page.NextCursor == (summaryPageCursor{partNumber: 1}) {
			t.Fatalf("pad=%d made no forward progress", pad)
		}
		if page.Parts[0].HandlesText != "" && !strings.Contains(page.Parts[0].HandlesText, row.EvidenceHandles[0]) {
			sawHandleMarker = true
		}
	}
	if !everAccepted {
		t.Fatal("monotonic sweep never accepted a page")
	}
	if !sawHandleMarker {
		t.Fatal("monotonic sweep never preserved omitted handle count when space permitted")
	}

	// Verify full multi-page byte-for-byte reconstruction at pad=0 (where handles marker fits).
	var combined strings.Builder
	cursor := summaryPageCursor{partNumber: 1}
	for cursor.rowIndex < len(prepared) {
		prev := cursor
		page, err := buildCompactionPage(t.Context(), baseInfo, prepared, cursor, pageBudget, 64)
		testutil.FailErr(t, "reconstruct monotonic pages", err)
		if tokenest.EstimateDefault(page.Text) > pageBudget || page.NextCursor == prev {
			t.Fatal("reconstruction stalled or exceeded budget")
		}
		for _, part := range page.Parts {
			combined.WriteString(part.Payload)
		}
		cursor = page.NextCursor
	}
	if !strings.Contains(combined.String(), row.Content) {
		t.Fatal("monotonic multi-page reconstruction lost verbatim supplied content")
	}
}
