package compaction

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/sourceref"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/tokenest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSourceDataPreservesToolEvidenceAcrossSegments(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	rows := []ContextMessage{
		{ID: "call", Ord: 1, Role: "assistant", ToolCalls: []api.ToolCall{
			{ID: "a", Name: "read", Args: map[string]any{"path": "one.go"}, ExtraContent: map[string]any{"private": "opaque-signature"}},
			{ID: "b", Name: "command", Args: map[string]any{"program": strings.Repeat("αβ", 100)}, ArgsRef: &api.ChatContentReference{Field: "arguments", ToolCallID: "b", SHA256: "digest"}, ArgsTruncated: true, ArgsMalformed: true},
		}},
		{ID: "host", Ord: 2, Role: "system", Content: "progress"},
		{ID: "second", Ord: 3, Role: "tool", ToolCallID: "b", ToolName: "command", Content: "second result"},
		{ID: "first", Ord: 4, Role: "tool", ToolCallID: "a", ToolName: "read", Content: "first result"},
	}
	sources, prepared, err := prepareContinuationSources(rows)
	testutil.FailErr(t, "prepare tool evidence", err)
	if len(sources) != len(rows) || len(prepared) != len(rows) {
		t.Fatal("source coverage missing")
	}
	recovered := map[string]string{}
	partCounts := map[string]int{}
	resultHeaders := map[string]summaryPagePart{}
	cursor := summaryPageCursor{partNumber: 1}
	for cursor.rowIndex < len(prepared) {
		page, err := buildCompactionPage(t.Context(), SessionInfo{}, prepared, cursor, 1024, 16)
		testutil.FailErr(t, "build compaction page", err)
		if tokenest.EstimateDefault(page.Text) > 1024 {
			t.Fatalf("page exceeded budget: %d > 1024", tokenest.EstimateDefault(page.Text))
		}
		for _, part := range page.Parts {
			if tokenest.EstimateDefault(part.Payload) > 16 {
				t.Fatalf("part %s#%d exceeded message budget: %d > 16", part.MessageID, part.Part, tokenest.EstimateDefault(part.Payload))
			}
			partCounts[part.MessageID]++
			if part.Part != partCounts[part.MessageID] {
				t.Fatalf("part numbering for %s = %d, want %d", part.MessageID, part.Part, partCounts[part.MessageID])
			}
			recovered[part.MessageID] += part.Payload
			if part.Role == "tool" {
				resultHeaders[part.MessageID] = part
			}
		}
		cursor = page.NextCursor
	}
	if partCounts["call"] < 2 {
		t.Fatalf("call row did not split across parts: %d", partCounts["call"])
	}
	for _, row := range rows {
		want, err := sourcePayload(row)
		testutil.FailErr(t, "encode source", err)
		if recovered[row.ID] != want {
			t.Fatalf("lost source %s:\ngot:  %q\nwant: %q", row.ID, recovered[row.ID], want)
		}
	}
	for _, want := range []string{
		`id=a name=read arguments={"path":"one.go"}`,
		`id=b name=command`,
		`"tool_call_id":"b"`,
		`"sha256":"digest"`,
		`arguments_truncated=true`,
		`arguments_malformed=true`,
	} {
		if !strings.Contains(recovered["call"], want) {
			t.Fatalf("call evidence missing %q in %q", want, recovered["call"])
		}
	}
	if strings.Contains(recovered["call"], "opaque-signature") {
		t.Fatal("opaque provider state leaked")
	}
	for _, id := range []string{"first", "second"} {
		part := resultHeaders[id]
		if part.ResultCallID == "" || part.ResultTool == "" {
			t.Fatalf("result %s lost linkage in header: %+v", id, part)
		}
	}
}

func TestSourceDataFailureRetainsAllReferences(t *testing.T) {
	rows := []ContextMessage{
		{ID: "bad", Role: "assistant", ToolCalls: []api.ToolCall{{Name: "read", Args: map[string]any{"bad": make(chan int)}}}},
		{ID: "later", Role: "user", Content: "later evidence"},
	}
	sources, _, err := prepareContinuationSources(rows)
	if err == nil || len(sources) != 2 {
		t.Fatal("invalid arguments lost references or failed open")
	}
	_, sources, _, err = NewSimpleCompactor(testCompactionConfig(), llmtest.Summarizer{Structured: SummaryFormatRequested, Text: "unused"}).summarizePrefix(t.Context(), SessionInfo{}, rows, nil)
	if err == nil || len(sources) != 2 {
		t.Fatal("invalid source did not refuse synthesis")
	}
	for _, source := range sources {
		if source.Disposition != "reference" {
			t.Fatal("failed source was marked summarized")
		}
	}
}

func TestEmptyAssistantCallsReceiveSummaryDisposition(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	rows := []ContextMessage{
		{ID: "call", Role: "assistant", ToolCalls: []api.ToolCall{{ID: "x", Name: "read", Args: map[string]any{"path": "app.go"}}}},
		{ID: "result", Role: "tool", ToolCallID: "x", ToolName: "read", Content: "source data"},
	}
	cfg := testCompactionConfig()
	cfg.SummaryMessageTokens = 32
	cfg.SummaryInputTokens = 4096
	cfg.ChunkMaxPerPass = 16
	_, sources, _, err := NewSimpleCompactor(cfg, llmtest.Summarizer{Structured: SummaryFormatRequested, Text: "read application"}).summarizePrefix(t.Context(), SessionInfo{}, rows, nil)
	testutil.FailErr(t, "summarize tool evidence", err)
	for _, source := range sources {
		if source.Disposition != "summary_and_reference" {
			t.Fatalf("source %s has disposition %s", source.MessageID, source.Disposition)
		}
	}
}

func TestToolEvidencePageBudgetKeepsPartialDisposition(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	rows := []ContextMessage{
		{ID: "call", Role: "assistant", ToolCalls: []api.ToolCall{{ID: "x", Name: "read", Args: map[string]any{"path": strings.Repeat("path", 2000)}}}},
		{ID: "result", Role: "tool", ToolCallID: "x", ToolName: "read", Content: "result"},
	}
	cfg := testCompactionConfig()
	cfg.SummaryMessageTokens = 32
	cfg.SummaryInputTokens = 1024
	cfg.ChunkMaxPerPass = 1
	_, sources, _, err := NewSimpleCompactor(cfg, llmtest.Summarizer{Structured: SummaryFormatRequested, Text: "partial call evidence"}).summarizePrefix(t.Context(), SessionInfo{}, rows, nil)
	if err == nil || len(sources) != 2 {
		t.Fatal("bounded work did not retain remaining source")
	}
	if sources[0].Disposition != "partial_summary_and_reference" || sources[1].Disposition != "reference" {
		t.Fatalf("incorrect source coverage: %+v", sources)
	}
}

func TestCompactionInputDropsSourceContextWithRows(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	var messages []ContextMessage
	for i := range 60 {
		target := api.NavigationTarget{ProjectID: "p", RootID: "r", Path: fmt.Sprintf("module%d/a.go", i), EntryKind: api.NavigationEntryKindFile}
		row := ContextMessage{ID: fmt.Sprintf("m%d", i), Ord: int64(i + 1), Role: string(api.MessageRoleTool), Content: target.Path + " " + strings.Repeat("padding ", 20)}
		row.SourceContext = &api.SourceContext{Locations: []api.NavigationTarget{target}}
		messages = append(messages, row)
	}
	_, rows, err := prepareContinuationSources(messages)
	testutil.FailErr(t, "prepare compaction sources", err)
	page, err := buildCompactionPage(t.Context(), SessionInfo{ID: "s"}, rows, summaryPageCursor{partNumber: 1}, 1024, 64)
	testutil.FailErr(t, "fit compaction page", err)
	if len(page.Messages) == 0 || len(page.Messages) >= len(messages) {
		t.Fatalf("fixture did not drop input rows: messages=%d total=%d", len(page.Messages), len(messages))
	}
	if len(page.Messages) != len(page.Parts) {
		t.Fatalf("page messages=%d parts=%d", len(page.Messages), len(page.Parts))
	}
	wantPaths := make(map[string]bool)
	for i, part := range page.Parts {
		wantPath := fmt.Sprintf("module%d/a.go", part.RowIndex)
		if page.Messages[i].SourceContext == nil || len(page.Messages[i].SourceContext.Locations) != 1 || page.Messages[i].SourceContext.Locations[0].Path != wantPath {
			t.Fatalf("page.Messages[%d].SourceContext = %+v, want %q", i, page.Messages[i].SourceContext, wantPath)
		}
		if strings.Contains(part.Payload, "a.go") {
			wantPaths[wantPath] = true
		}
	}
	if len(wantPaths) == 0 {
		t.Fatal("fixture retained no mentioned source paths")
	}
	got := sourceref.ForResponseWithAreas(page.Messages, "a.go", projectroot.SessionAreas{}, nil)
	if got == nil || len(got.Locations) != len(wantPaths) {
		t.Fatalf("retained locations = %+v, want exact count %d", got, len(wantPaths))
	}
	for _, loc := range got.Locations {
		if !wantPaths[loc.Path] {
			t.Fatalf("dropped compaction row supplied source %q (wanted %v)", loc.Path, wantPaths)
		}
		delete(wantPaths, loc.Path)
	}
	if len(wantPaths) != 0 {
		t.Fatalf("included compaction rows missing sources: %v", wantPaths)
	}
}
