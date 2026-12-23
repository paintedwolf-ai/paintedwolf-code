package compaction

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/recall/recallargs"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

func recallTestCtx(t *testing.T) context.Context {
	t.Helper()
	return toolreach.WithRequest(t.Context(), promptstest.StockToolReach(t, "recall"))
}

var renderedRecallCallRE = regexp.MustCompile("`(recall\\([^`]*\\))`")

// recallCalls returns the executable recall calls a record emits.
func recallCalls(text string) []string {
	var calls []string
	for _, m := range renderedRecallCallRE.FindAllStringSubmatch(text, -1) {
		calls = append(calls, m[1])
	}
	return calls
}

func TestContinuationRecordNamesRecallByHandle(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	summary := compactionSummary{
		Facts:     []messageview.ContinuationSummaryItem{{Text: "registry listens on 127.0.0.1:8200"}},
		Completed: []messageview.ContinuationSummaryItem{{Text: "crate published"}},
		Reacquire: []messageview.ContinuationSummaryItem{{Text: "config.toml (read#4) before editing the registry block"}},
	}
	sources := []CompactedSource{
		{Handles: []string{"read#4"}, Tool: "read", MessageID: "t1"},
		{Tool: "command", MessageID: "t2"},
	}
	wantRows := []map[string]any{
		{"handles": []map[string]any{{"id": "read#4", "recall_call": recallargs.HandleCall("read#4")}}, "tool": "read", "message_id": "t1"},
		{"handles": []map[string]any{}, "tool": "command", "message_id": "t2"},
	}

	for _, tc := range []struct {
		name          string
		ctx           context.Context
		recall        bool
		wantReacquire []string
		wantCalls     []string
	}{
		{"established reach with recall", recallTestCtx(t), true, []string{"config.toml (read#4) before editing the registry block"}, []string{`recall(query="handle:read#4")`}},
		{"unestablished reach", context.Background(), true, nil, nil},
		{"profile without recall", recallTestCtx(t), false, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reach, occurrence := continuationOccurrence(tc.ctx, summary, sources, tc.recall, 0)
			if got := occurrence["compacted_sources"]; !reflect.DeepEqual(got, wantRows) {
				t.Fatalf("source rows = %#v, want %#v", got, wantRows)
			}
			if got := occurrence["facts"].([]string); !reflect.DeepEqual(got, []string{"registry listens on 127.0.0.1:8200"}) {
				t.Fatalf("facts = %v", got)
			}
			if got := occurrence["reacquire"].([]string); !reflect.DeepEqual(got, tc.wantReacquire) {
				t.Fatalf("reacquire = %v, want %v", got, tc.wantReacquire)
			}
			if offersRecall := slices.Contains(reach.OfferedNames(), "recall"); offersRecall != (tc.wantCalls != nil) {
				t.Fatalf("reach offers recall = %v", offersRecall)
			}
			text, err := renderContinuation(tc.ctx, summary, sources, tc.recall, 0)
			testutil.FailErr(t, "render continuation record", err)
			if got := recallCalls(text); !reflect.DeepEqual(got, tc.wantCalls) {
				t.Fatalf("recall calls = %v, want %v", got, tc.wantCalls)
			}
		})
	}
}

func TestContinuationExplicitQuotaKeepsCanonicalRecovery(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	record := &messageview.Continuation{Format: messageview.ContinuationFormat, Window: 1_000_000, ThroughOrd: 700,
		Summary: messageview.ContinuationSummary{Facts: []messageview.ContinuationSummaryItem{{Text: strings.Repeat("Recorded fact. ", 40)}}}}
	text, err := RenderContinuation(recallTestCtx(t), record, true, 96)
	testutil.FailErr(t, "render bounded continuation", err)
	if record.Level != "references" || !strings.Contains(text, `history.through_ord=700`) {
		t.Fatalf("quota lost recovery coordinates: %s", text)
	}
	if len(record.Summary.Facts) != 1 {
		t.Fatal("presentation quota changed retained summary data")
	}
	record.Sources = []messageview.ContinuationSource{
		{MessageID: "original-call", Tool: "read"},
		{MessageID: "original-result", Tool: "read", Handles: []string{"read#1"}},
		{MessageID: "later-acknowledgment"},
	}
	text, err = RenderContinuation(recallTestCtx(t), record, true, 192)
	testutil.FailErr(t, "render useful recovery addresses", err)
	for _, want := range []string{"original-call", `recall(query="handle:read#1")`, `history.format="record"`} {
		if !strings.Contains(text, want) {
			t.Fatalf("references lost %s: %s", want, text)
		}
	}
	if strings.Contains(text, "later-acknowledgment") {
		t.Fatal("recovery addresses displaced evidence with a later acknowledgment")
	}
}

func TestSessionCompactionRecordCarriesRemovedHandles(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	cfg := testCompactionConfig()
	cfg.ModelContextWindow = 32768
	cfg.KeepRecentMessages = 1
	cfg.ChunkTokenThreshold = 1_000_000
	msgs := []ContextMessage{
		{ID: "u1", Role: string(api.MessageRoleUser), Content: strings.Repeat("evidence line\n", 3000)},
		{ID: "a1", Role: string(api.MessageRoleAssistant), Content: "Reading the config.", ToolCalls: []api.ToolCall{{ID: "tc1", Name: "read"}}},
		{ID: "t1", Role: string(api.MessageRoleTool), ToolName: "read", Content: "registry = local", EvidenceHandles: []string{"read#7"}},
		{ID: "a2", Role: string(api.MessageRoleAssistant), Content: strings.Repeat("anchored output\n", 3000)},
		{ID: "u2", Role: string(api.MessageRoleUser), Content: "continue"},
	}
	for i := range msgs {
		msgs[i].Ord = int64(i + 1)
	}
	c := NewSimpleCompactor(cfg, llmtest.Summarizer{Structured: SummaryFormatRequested, Text: "compacted context"})
	out, report, err := c.Compact(recallTestCtx(t), SessionInfo{ID: "s1", RecallAvailable: true}, msgs, 100)
	testutil.FailErr(t, "Compact", err)
	if !report.SessionCompacted {
		t.Fatalf("expected a session summary, got %+v", report)
	}
	var record string
	for _, m := range out {
		if len(m.ContentParts) > 0 && m.ContentParts[0].Source == "compaction_summary" {
			record = m.Content
		}
	}
	if record == "" {
		t.Fatalf("no compaction summary row in %d messages", len(out))
	}
	if !strings.Contains(record, "`read#7` (read)") || !strings.Contains(record, `recall(history.`) {
		t.Fatalf("record must name the removed row's handle and the way back to it:\n%s", record)
	}
}

// The banner body excludes closing brackets so the transcript can parse it.
var compactionBannerRE = regexp.MustCompile(`^\[compacted [^\]]*\]`)

func TestShrunkChunkBannerNamesRecallHandle(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	cfg := testCompactionConfig()
	cfg.ChunkTokenThreshold = 100
	cfg.ChunkTargetTokens = 200
	compactor := NewChunkCompactor(cfg, llmtest.Summarizer{Structured: SummaryFormatRequested, Text: "errors in main.go"})
	content := strings.Repeat("line\n", 500)
	chunk := ContentChunk{Class: testChunkDiet("command", ""), MessageIndex: 0, Kind: ChunkKindToolResult, ToolName: "command", EvidenceHandles: []string{"command#3"}, Tokens: 500}
	out, _, err := compactor.CompactChunk(context.Background(), chunk, content)
	testutil.FailErr(t, "CompactChunk", err)
	banner := compactionBannerRE.FindString(out)
	if banner == "" {
		t.Fatalf("shrunk chunk lost its banner shape: %q", out[:minInt(120, len(out))])
	}
	if !strings.Contains(banner, "; recall handle:command#3]") {
		t.Fatalf("banner must name the handle so the full observation stays one recall away: %q", banner)
	}

	bare := ContentChunk{Class: testChunkDiet("", ""), MessageIndex: 0, Kind: ChunkKindUserPaste, Tokens: 500}
	out, _, err = compactor.CompactChunk(context.Background(), bare, content)
	testutil.FailErr(t, "CompactChunk without handles", err)
	if strings.Contains(out, "recall") {
		t.Fatalf("a row that minted no handle must not point at recall: %q", out[:minInt(160, len(out))])
	}
}

func TestChunkPassForwardsRowHandlesToBanner(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	cfg := testCompactionConfig()
	msgs := []ContextMessage{
		{ID: "u1", Role: string(api.MessageRoleUser), Content: "survey"},
		{ID: "a1", Role: string(api.MessageRoleAssistant), Content: "Surveying."},
		{ID: "t1", Role: string(api.MessageRoleTool), ToolName: "git_diff", Content: strings.Repeat("line\n", 4000), EvidenceHandles: []string{"git_diff#12"}},
		{ID: "a2", Role: string(api.MessageRoleAssistant), Content: "aged past hot"},
	}
	c := NewSimpleCompactor(cfg, llmtest.Summarizer{Structured: SummaryFormatRequested, Text: "orientation summary"})
	out, n := c.CompactOversizedChunksOnly(context.Background(), SessionInfo{}, msgs)
	if n == 0 {
		t.Fatal("aged oversized tool result must shrink")
	}
	if !strings.Contains(out[2].Content, "recall handle:git_diff#12") {
		t.Fatalf("shrunk row must carry its handle: %q", out[2].Content[:minInt(200, len(out[2].Content))])
	}
}

func TestContinuationWithoutSummarizerKeepsInstructionsAndRecovery(t *testing.T) {
	cfg := testCompactionConfig()
	cfg.ChunkTokenThreshold = 1000000
	cfg.KeepRecentMessages = 2
	cfg.MessageSlice = 12
	messages := []ContextMessage{{ID: "constraint", Ord: 1, Role: "user", Content: "Preserve column order", ContextPinned: true}}
	for i := 2; i < 24; i++ {
		messages = append(messages, ContextMessage{ID: fmt.Sprintf("source-%d", i), Ord: int64(i), Role: "assistant", Content: strings.Repeat("observation ", 400)})
	}
	messages = append(messages, ContextMessage{ID: "continue", Ord: 24, Role: "user", Content: "Continue", ContextPinned: true})
	out, report, err := NewSimpleCompactor(cfg, nil).Compact(recallTestCtx(t), SessionInfo{ID: "session", RecallAvailable: true}, messages, 100)
	testutil.FailErr(t, "compact without synthesis", err)
	if !report.SessionCompacted || report.Continuation == nil || report.Continuation.Reason != "references_only" {
		t.Fatalf("missing recoverable fallback: %+v", report)
	}
	if report.Continuation.ThroughOrd != 13 || len(report.Continuation.Sources) != 12 {
		t.Fatalf("incorrect covered prefix: %+v", report.Continuation)
	}
	ids := retainedMessageIDs(out)
	for _, id := range []string{"constraint", "continue", "source-14", "source-23"} {
		if _, ok := ids[id]; !ok {
			t.Fatalf("lost retained row %s", id)
		}
	}
	if !strings.Contains(out[1].Content, `recall(history.after_ord=0, history.through_ord=13)`) {
		t.Fatal("fallback does not explain canonical recovery")
	}
}

func TestContinuationSegmentsCoverWholeUnicodeObservation(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	body := strings.Repeat("αβγ\n", 700)
	msg := ContextMessage{ID: "read", Ord: 7, Role: "tool", Content: body, ToolName: "read"}
	sources, rows, err := prepareContinuationSources([]ContextMessage{msg})
	testutil.FailErr(t, "prepare sources", err)
	var recovered strings.Builder
	cursor := summaryPageCursor{partNumber: 1}
	for cursor.rowIndex < len(rows) {
		page, err := buildCompactionPage(t.Context(), SessionInfo{}, rows, cursor, 1024, 64)
		testutil.FailErr(t, "build unicode page", err)
		for _, part := range page.Parts {
			recovered.WriteString(part.Payload)
		}
		cursor = page.NextCursor
	}
	projected, err := sourcePayload(msg)
	testutil.FailErr(t, "project source", err)
	if recovered.String() != projected || len(sources) != 1 || sources[0].Disposition != "reference" {
		t.Fatal("segmentation omitted source material")
	}
}

func TestContinuationCarriesEarlierSummaryThroughFailedSynthesis(t *testing.T) {
	cfg := testCompactionConfig()
	prior := &messageview.Continuation{Format: 1, ThroughOrd: 10, RemovedRows: 8,
		Summary: messageview.ContinuationSummary{
			Facts:     []messageview.ContinuationSummaryItem{{Text: "sorting is descending", StartOrd: 1, EndOrd: 10}},
			Completed: []messageview.ContinuationSummaryItem{{Text: "index built", StartOrd: 1, EndOrd: 10}},
		}}
	summary, sources, _, err := NewSimpleCompactor(cfg, nil).summarizePrefix(t.Context(), SessionInfo{PriorContinuation: prior},
		[]ContextMessage{{ID: "source", Ord: 11, Role: "assistant", Content: "new observation"}}, nil)
	if err == nil || len(sources) != 1 || summary.Facts[0].Text != "sorting is descending" || summary.Completed[0].Text != "index built" {
		t.Fatal("failed synthesis lost the earlier continuation")
	}
}

func TestRepeatedContinuationKeepsBoundedEvidenceAddresses(t *testing.T) {
	record := &messageview.Continuation{Format: 1, ThroughOrd: 2,
		Summary: messageview.ContinuationSummary{Facts: []messageview.ContinuationSummaryItem{{Text: "Recorded checksum", StartOrd: 1, EndOrd: 2}}},
		Sources: []messageview.ContinuationSource{
			{MessageID: "original-call", Ord: 1, Tool: "read"},
			{MessageID: "original-result", Ord: 2, Tool: "read", Handles: []string{"read#1"}},
		}}
	for generation := 0; generation < 500; generation++ {
		var removed []ContextMessage
		var sources []messageview.ContinuationSource
		for i := 0; i < 3; i++ {
			ord := int64(generation*3 + i + 3)
			id := fmt.Sprintf("ack-%d", ord)
			removed = append(removed, ContextMessage{ID: id, Ord: ord, Role: "assistant", Content: "Ready"})
			sources = append(sources, messageview.ContinuationSource{MessageID: id, Ord: ord, Disposition: "reference"})
		}
		record = continuationFor(SessionInfo{PriorContinuation: record}, removed, priorSummary(record), sources, nil, prefixGapState{unreadGapOrd: record.UnsummarizedGapOrd}, DefaultCompactionConfig().MaxContinuationSources)
		if len(record.Sources) > DefaultCompactionConfig().MaxContinuationSources || record.ThroughOrd != removed[2].Ord {
			t.Fatal("repeated continuation grew its index or lost canonical coverage")
		}
	}
	found := map[string]bool{}
	for _, source := range record.Sources {
		found[source.MessageID] = true
	}
	if !found["original-call"] || !found["original-result"] || record.Summary.Facts[0].Text != "Recorded checksum" {
		t.Fatal("later acknowledgments displaced retained facts or their evidence addresses")
	}
	updated := capContinuationSources(mergeAllContinuationSources(record, []messageview.ContinuationSource{{MessageID: "original-result", Ord: 2, Tool: "read", Disposition: messageview.ContinuationSourceSummary}}), DefaultCompactionConfig().MaxContinuationSources, record.SummaryThroughOrd)
	for _, source := range updated {
		if source.MessageID == "original-result" && source.Disposition != messageview.ContinuationSourceSummary {
			t.Fatal("retention kept a superseded source disposition")
		}
	}
}

func TestDurableCompactionScalesRecentTailToReceiverBudget(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	cfg := testCompactionConfig()
	cfg.ModelContextWindow, cfg.KeepRecentMessages = 8192, 16
	rows := []ContextMessage{
		{ID: "old-request", Ord: 1, Role: "user", Content: "Read observations"},
		{ID: "call", Ord: 2, Role: "assistant", ToolCalls: []api.ToolCall{{ID: "read", Name: "read"}}},
		{ID: "result", Ord: 3, Role: "tool", ToolName: "read", ToolCallID: "read", EvidenceHandles: []string{"read#1"}, Content: strings.Repeat("Recorded observation. ", 1500)},
		{ID: "answer", Ord: 4, Role: "assistant", Content: "Read complete"},
		{ID: "current", Ord: 5, Role: "user", Content: "Continue", ContextPinned: true},
	}
	reduction, err := NewSimpleCompactor(cfg, nil).compactSession(t.Context(), SessionInfo{RecallAvailable: true}, rows, 1000)
	out, record := reduction.messages, reduction.continuation
	testutil.FailErr(t, "compact receiver-sized recent tail", err)
	if len(out) == 0 || record == nil || record.ThroughOrd < 3 {
		t.Fatal("fixed recent-message retention prevented recoverable compaction")
	}
	found := false
	for _, source := range record.Sources {
		found = found || source.MessageID == "result" && len(source.Handles) == 1 && source.Handles[0] == "read#1"
	}
	if !found || out[len(out)-1].ID != "current" {
		t.Fatal("durable reduction lost evidence recovery or the current instruction")
	}
}

func TestContinuationRepresentationScalesWithReceiver(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	for _, tc := range []struct {
		window int
		level  string
	}{{2048, "references"}, {8192, "compact"}, {131072, "detailed"}} {
		record := &messageview.Continuation{ThroughOrd: 500, Window: tc.window, Reason: "summarized"}
		for range 8 {
			record.Summary.Facts = append(record.Summary.Facts, messageview.ContinuationSummaryItem{Text: strings.Repeat("detail ", 45)})
		}
		for range 5 {
			record.Summary.Completed = append(record.Summary.Completed, messageview.ContinuationSummaryItem{Text: strings.Repeat("completed ", 25)})
		}
		text, err := RenderContinuation(recallTestCtx(t), record, true, 0)
		testutil.FailErr(t, "render receiver representation", err)
		if record.Level != tc.level {
			t.Fatalf("window %d selected %s, want %s", tc.window, record.Level, tc.level)
		}
		if !strings.Contains(text, `history.through_ord=500`) {
			t.Fatal("representation omitted its recovery coordinates")
		}
	}
}

type continuationRankFixture struct {
	ids []string
	err error
}

func (f continuationRankFixture) RankContinuation(_ context.Context, _ SessionInfo, sources []messageview.ContinuationSource) ([]string, error) {
	if len(sources[0].Handles) > 0 {
		sources[0].Handles[0] = "changed by ranker"
	}
	return f.ids, f.err
}

func TestOptionalContinuationRankingCannotDropOrInventSources(t *testing.T) {
	for _, tc := range []struct {
		ids   []string
		err   error
		first string
	}{
		{[]string{"b", "a"}, nil, "b"},
		{[]string{"a"}, nil, "a"},
		{[]string{"a", "a"}, nil, "a"},
		{[]string{"b", "unknown"}, nil, "a"},
		{[]string{"b", "a"}, errors.New("unavailable"), "a"},
	} {
		record := &messageview.Continuation{ThroughOrd: 20, Sources: []messageview.ContinuationSource{{MessageID: "a", Handles: []string{"read#1"}}, {MessageID: "b"}}}
		compactor := NewSimpleCompactor(testCompactionConfig(), nil).WithContinuationRanker(continuationRankFixture{tc.ids, tc.err}).WithConfig(testCompactionConfig())
		compactor.rankContinuation(t.Context(), SessionInfo{}, record)
		if len(record.Sources) != 2 || record.Sources[0].MessageID != tc.first || record.ThroughOrd != 20 {
			t.Fatal("ranking changed the host retention contract")
		}
		for _, source := range record.Sources {
			if source.MessageID == "a" && source.Handles[0] != "read#1" {
				t.Fatal("ranker mutated host source coordinates")
			}
		}
	}
	record := &messageview.Continuation{Sources: []messageview.ContinuationSource{{MessageID: "a"}}}
	NewSimpleCompactor(testCompactionConfig(), nil).rankContinuation(t.Context(), SessionInfo{}, record)
	if record.Sources[0].MessageID != "a" {
		t.Fatal("absent ranking changed the baseline")
	}
}

func TestContinuationSourcesProvideExecutableRecovery(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	record := &messageview.Continuation{ThroughOrd: 42, Window: 16384, Reason: "references_only", Sources: []messageview.ContinuationSource{
		{MessageID: "first-call", Ord: 3, Tool: "read"},
		{MessageID: "first-result", Ord: 4, Tool: "read", Handles: []string{"read#1"}},
	}}
	for _, quota := range []int{0, 192} {
		text, err := RenderContinuation(recallTestCtx(t), record, true, quota)
		testutil.FailErr(t, "render direct recovery", err)
		for _, want := range []string{`recall(query="handle:read#1")`, `recall(history.after_ord=0, history.format="record", history.message_id="first-call", history.through_ord=42)`} {
			if !strings.Contains(text, want) {
				t.Fatalf("recovery address missing %q: %s", want, text)
			}
		}
	}
}
