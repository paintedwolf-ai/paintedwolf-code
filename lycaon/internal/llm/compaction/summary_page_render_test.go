package compaction

import (
	"context"
	"fmt"
	"math/rand/v2"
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
		for range n {
			b.WriteString(alphabet[rng.IntN(len(alphabet))])
		}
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
	reconstructed := make(map[string]string)
	seenPart := make(map[string]int)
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
			seenPart[part.MessageID]++
			if part.Part != seenPart[part.MessageID] {
				t.Fatalf("row %s part = %d, want %d", part.MessageID, part.Part, seenPart[part.MessageID])
			}
			wantHeader := fmt.Sprintf("- message_id=%s ordinal=%d part=%d ", part.MessageID, part.Ord, part.Part)
			if !strings.Contains(page.Text, wantHeader) {
				t.Fatalf("page %d missing header %q", pages, wantHeader)
			}
			if !strings.Contains(page.Text, part.Payload) {
				t.Fatalf("page %d altered payload bytes for %s#%d", pages, part.MessageID, part.Part)
			}
			reconstructed[part.MessageID] += part.Payload
		}
		cursor = page.NextCursor
	}
	for i, row := range rows {
		want, err := sourcePayload(row)
		testutil.FailErr(t, "compute expected payload", err)
		if reconstructed[row.ID] != want {
			t.Fatalf("row %d (%s) payload mismatch:\ngot  len=%d\nwant len=%d", i, row.ID, len(reconstructed[row.ID]), len(want))
		}
		if suppliedText[row.ID] != "" && !strings.Contains(reconstructed[row.ID], suppliedText[row.ID]) {
			t.Fatalf("row %d (%s) lost verbatim supplied text", i, row.ID)
		}
		if row.Content == "" && seenPart[row.ID] < 2 {
			t.Fatalf("oversized empty-text row %s did not split across parts (parts=%d)", row.ID, seenPart[row.ID])
		}
	}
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
	_, prepared, err := prepareContinuationSources([]ContextMessage{row})
	testutil.FailErr(t, "prepare tight row", err)

	info := SessionInfo{ID: "tight", CurrentRequest: &api.Message{Role: api.MessageRoleUser, Content: "Check build status."}}
	baseText, err := renderCompactionUserPrompt(t.Context(), info, nil)
	testutil.FailErr(t, "measure base prompt", err)
	headerRunes := utf8.RuneCountInString(formatPartHeaderPrefix(prepared[0], 1, false)) + 2
	baseHeaderTokens := (utf8.RuneCountInString(baseText) + headerRunes + tokenest.DefaultDivisor - 1) / tokenest.DefaultDivisor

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
		if combined.String() != row.Content {
			t.Fatalf("remainder=%d lost payload bytes", remainderTokens)
		}
		if remainderTokens < tokenest.EstimateDefault(row.Content) && pages < 2 {
			t.Fatalf("remainder=%d did not split row across pages", remainderTokens)
		}
	}

	// Smaller retry budget cuts smaller parts and succeeds.
	cfg := testCompactionConfig()
	cfg.SummaryInputTokens = baseHeaderTokens + 48
	cfg.SummaryRetryInputTokens = baseHeaderTokens + 12
	cfg.SummaryMessageTokens = 48
	cfg.ChunkMaxPerPass = 8
	summarizer := &retryOnceSummarizer{failCall: 1}
	_, sources, err := NewSimpleCompactor(cfg, summarizer).summarizePrefix(t.Context(), info, []ContextMessage{row}, nil)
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
	return `{"facts":["observed"],"completed":[],"pending":[],"reacquire":[],"constraints":[]}`, nil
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
		if len(part.EvidenceHandles) == 0 || part.OmittedHandles == 0 {
			t.Fatalf("part %d expected partial handles and omitted count, got kept=%d omitted=%d", i, len(part.EvidenceHandles), part.OmittedHandles)
		}
		if len(part.EvidenceHandles)+part.OmittedHandles != len(handles) {
			t.Fatalf("part %d kept(%d)+omitted(%d) != total(%d)", i, len(part.EvidenceHandles), part.OmittedHandles, len(handles))
		}
		wantOmitted := fmt.Sprintf("+%d omitted", part.OmittedHandles)
		if !strings.Contains(part.HandlesText, wantOmitted) {
			t.Fatalf("part %d missing %q in %q", i, wantOmitted, part.HandlesText)
		}
	}

	// Single handle longer than half width -> 0 kept, +1 omitted.
	longHandleRow := ContextMessage{
		ID:              "one-long-handle",
		Ord:             13,
		Role:            "tool",
		Content:         "short body",
		EvidenceHandles: []string{strings.Repeat("h", 100)},
	}
	_, preparedLong, err := prepareContinuationSources([]ContextMessage{longHandleRow})
	testutil.FailErr(t, "prepare long handle row", err)
	longPage, err := buildCompactionPage(t.Context(), SessionInfo{}, preparedLong, summaryPageCursor{partNumber: 1}, 1024, messageBudget)
	testutil.FailErr(t, "build long handle page", err)
	if len(longPage.Parts) != 1 || len(longPage.Parts[0].EvidenceHandles) != 0 || longPage.Parts[0].OmittedHandles != 1 {
		t.Fatalf("long handle part = %+v, want 0 kept / 1 omitted", longPage.Parts)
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
	_, sources, err := NewSimpleCompactor(cfg, fullSum).summarizePrefix(t.Context(), SessionInfo{ID: "order"}, rows, nil)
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
	_, limitedSources, err := NewSimpleCompactor(cfgLimited, limitedSum).summarizePrefix(t.Context(), SessionInfo{ID: "limit"}, rows, nil)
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
