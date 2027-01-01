package compaction

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tokenest"
	"github.com/lycaon/lycaon/pkg/api"
)

func marshalSummaryReply(t *testing.T, facts, completed, reacquire []string) string {
	t.Helper()
	if facts == nil {
		facts = []string{}
	}
	if completed == nil {
		completed = []string{}
	}
	if reacquire == nil {
		reacquire = []string{}
	}
	raw, err := json.Marshal(map[string][]string{
		"facts":     facts,
		"completed": completed,
		"reacquire": reacquire,
	})
	testutil.FailErr(t, "marshal summary reply", err)
	return string(raw)
}

func numberedLines(prefix string, count int) []string {
	out := make([]string, count)
	for i := range count {
		out[i] = fmt.Sprintf("%s-%02d", prefix, i+1)
	}
	return out
}

func dispositionByID(sources []messageview.ContinuationSource) map[string]string {
	out := make(map[string]string, len(sources))
	for _, s := range sources {
		out[s.MessageID] = s.Disposition
	}
	return out
}

func TestSummaryKeepsEveryPageThatFits(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	replies := []struct {
		facts, completed, reacquire []string
	}{
		{numberedLines("p1-fact", 8), numberedLines("p1-done", 5), numberedLines("p1-req", 8)},
		{numberedLines("p2-fact", 8), numberedLines("p2-done", 5), numberedLines("p2-req", 8)},
		{numberedLines("p3-fact", 8), numberedLines("p3-done", 5), numberedLines("p3-req", 8)},
	}
	call := 0
	c := savingsCompactor(t, continuationTestSummarizer(func(context.Context, string, string, int) (string, error) {
		if call >= len(replies) {
			t.Fatalf("unexpected summarizer call %d", call+1)
		}
		r := replies[call]
		call++
		return marshalSummaryReply(t, r.facts, r.completed, r.reacquire), nil
	}))
	c.cfg.ModelContextWindow = 32768
	// Size each row to fill its own page without splitting or pulling the next row onto it.
	c.cfg.SummaryInputTokens = 700
	c.cfg.SummaryMessageTokens = 600
	c.cfg.ChunkMaxPerPass = 8

	rows := []ContextMessage{
		{ID: "m1", Ord: 1, Role: string(api.MessageRoleAssistant), Content: "page-1 " + strings.Repeat("a", 1793)},
		{ID: "m2", Ord: 2, Role: string(api.MessageRoleAssistant), Content: "page-2 " + strings.Repeat("b", 1513)},
		{ID: "m3", Ord: 3, Role: string(api.MessageRoleAssistant), Content: "page-3 " + strings.Repeat("c", 1193)},
	}

	summary, sources, _, err := c.summarizePrefix(t.Context(), SessionInfo{ID: "s-three-pages"}, rows, nil)
	testutil.FailErr(t, "summarize three pages", err)
	if call != 3 {
		t.Fatalf("summarizer calls = %d, want 3", call)
	}

	wantFacts := slices.Concat(replies[0].facts, replies[1].facts, replies[2].facts)
	wantCompleted := slices.Concat(replies[0].completed, replies[1].completed, replies[2].completed)
	wantReacquire := slices.Concat(replies[0].reacquire, replies[1].reacquire, replies[2].reacquire)

	if !slices.Equal(summaryItemTexts(summary.Facts), wantFacts) {
		t.Fatalf("facts = %v, want %v", summaryItemTexts(summary.Facts), wantFacts)
	}
	if !slices.Equal(summaryItemTexts(summary.Completed), wantCompleted) {
		t.Fatalf("completed = %v, want %v", summaryItemTexts(summary.Completed), wantCompleted)
	}
	if !slices.Equal(summaryItemTexts(summary.Reacquire), wantReacquire) {
		t.Fatalf("reacquire = %v, want %v", summaryItemTexts(summary.Reacquire), wantReacquire)
	}
	for i, fact := range summary.Facts {
		if page := int64(i/8 + 1); fact.StartOrd != page || fact.EndOrd != page {
			t.Fatalf("fact[%d] range = [%d,%d], want [%d,%d]", i, fact.StartOrd, fact.EndOrd, page, page)
		}
	}
	for id, disposition := range dispositionByID(sources) {
		if disposition != messageview.ContinuationSourceSummary {
			t.Fatalf("source %s = %s, want summarized", id, disposition)
		}
	}

	record := continuationFor(SessionInfo{ID: "s-three-pages"}, rows, summary, sources, prefixGapState{}, DefaultCompactionConfig().MaxContinuationSources)
	if record.SummaryThroughOrd != 3 {
		t.Fatalf("SummaryThroughOrd = %d, want 3", record.SummaryThroughOrd)
	}
}

// longFact is near the longest item a page may return. The smallest record has
// room for three of them.
func longFact(name string) string { return name + " " + strings.Repeat("f", 145-len(name)) }

func TestSummaryWithoutRoomForEveryPageKeepsBothEnds(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	rows := []ContextMessage{
		{ID: "m1", Ord: 1, Role: string(api.MessageRoleAssistant), Content: "row-1 " + strings.Repeat("a", 1394)},
		{ID: "m2", Ord: 2, Role: string(api.MessageRoleAssistant), Content: "row-2 " + strings.Repeat("b", 1304)},
		{ID: "m3", Ord: 3, Role: string(api.MessageRoleAssistant), Content: "row-3 " + strings.Repeat("c", 1214)},
		{ID: "m4", Ord: 4, Role: string(api.MessageRoleAssistant), Content: "row-4 " + strings.Repeat("d", 1094)},
	}
	call := 0
	c := savingsCompactor(t, continuationTestSummarizer(func(context.Context, string, string, int) (string, error) {
		call++
		return marshalSummaryReply(t, []string{longFact(fmt.Sprintf("page-%d", call)), longFact(fmt.Sprintf("more-%d", call))}, nil, nil), nil
	}))
	c.cfg.ModelContextWindow = 1024
	c.cfg.SummaryInputTokens = 600
	c.cfg.SummaryMessageTokens = 500
	c.cfg.ChunkMaxPerPass = 8

	summary, sources, _, err := c.summarizePrefix(t.Context(), SessionInfo{ID: "s-evict"}, rows, nil)
	testutil.FailErr(t, "summarize more pages than fit", err)
	var pages []uint64
	for _, fact := range summary.Facts {
		pages = append(pages, fact.PageID)
	}
	if call != 4 || !slices.Equal(pages, []uint64{1, 2, 4}) {
		t.Fatalf("calls = %d, pages with a fact = %v; want 4 calls and pages 1, 2 and 4", call, pages)
	}
	disps := dispositionByID(sources)
	if disps["m1"] != messageview.ContinuationSourceSummary || disps["m2"] != messageview.ContinuationSourceSummary ||
		disps["m3"] != messageview.ContinuationSourceReference || disps["m4"] != messageview.ContinuationSourceSummary {
		t.Fatalf("dispositions = %+v, want only m3 without a summary", disps)
	}
}

func TestSummaryLaterObservationAndDuplicateKeepNewestPositionAndRange(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	rows := []ContextMessage{
		{ID: "m1", Ord: 1, Role: string(api.MessageRoleAssistant), Content: "row-1 " + strings.Repeat("a", 1394)},
		{ID: "m2", Ord: 2, Role: string(api.MessageRoleAssistant), Content: "row-2 " + strings.Repeat("b", 1274)},
		{ID: "m3", Ord: 3, Role: string(api.MessageRoleAssistant), Content: "row-3 " + strings.Repeat("c", 1144)},
	}

	// Early observation on page 1, later observation and duplicate on page 3.
	page1 := append([]string{"suite-status: failed", "shared-clue"}, numberedLines("p1-extra", 6)...)
	page2 := numberedLines("p2-fill", 8)
	page3 := append([]string{"shared-clue", "suite-status: passed"}, numberedLines("p3-extra", 6)...)

	replies := [][]string{page1, page2, page3}
	call := 0
	c := savingsCompactor(t, continuationTestSummarizer(func(context.Context, string, string, int) (string, error) {
		r := replies[call]
		call++
		return marshalSummaryReply(t, r, nil, nil), nil
	}))
	c.cfg.ModelContextWindow = 32768
	c.cfg.SummaryInputTokens = 600
	c.cfg.SummaryMessageTokens = 500
	c.cfg.ChunkMaxPerPass = 8

	summary, sources, _, err := c.summarizePrefix(t.Context(), SessionInfo{ID: "s-dup"}, rows, nil)
	testutil.FailErr(t, "summarize with duplicate and updated subject", err)
	if call != 3 {
		t.Fatalf("calls = %d, want 3", call)
	}

	texts := summaryItemTexts(summary.Facts)
	if early, late := slices.Index(texts, "suite-status: failed"), slices.Index(texts, "suite-status: passed"); early < 0 || late < early {
		t.Fatalf("observations are not in the order they were made: %v", texts)
	}
	// Duplicate "shared-clue" must appear once, at its newest position (index 15) with range [3,3] and page 3.
	dupIndex := -1
	dupCount := 0
	for i, item := range summary.Facts {
		if item.Text == "shared-clue" {
			dupIndex = i
			dupCount++
		}
	}
	if dupCount != 1 || dupIndex != 15 || summary.Facts[dupIndex].StartOrd != 3 || summary.Facts[dupIndex].EndOrd != 3 || summary.Facts[dupIndex].PageID != 3 {
		t.Fatalf("duplicate item count=%d index=%d item=%+v, want count=1 index=15 range=[3,3] page=3", dupCount, dupIndex, summary.Facts[max(0, dupIndex)])
	}
	disps := dispositionByID(sources)
	if disps["m1"] != "summary_and_reference" || disps["m2"] != "summary_and_reference" || disps["m3"] != "summary_and_reference" {
		t.Fatalf("dispositions = %+v", disps)
	}
}

func TestSummarySplitSourceAcrossPagesEvictionSemantics(t *testing.T) {
	// Directly exercise recordAcceptedPageParts, reconcileSourceDispositions, and appendSummaryPage
	// for a source (row 1, ord 2) split across Page 1 ([1..2], more=true) and Page 2 ([2..3], more=false).
	sources := []messageview.ContinuationSource{
		{MessageID: "m1", Ord: 1, Disposition: "reference"},
		{MessageID: "m2-split", Ord: 2, Disposition: "reference"},
		{MessageID: "m3", Ord: 3, Disposition: "reference"},
		{MessageID: "m4", Ord: 4, Disposition: "reference"},
		{MessageID: "m5", Ord: 5, Disposition: "reference"},
	}

	page1Parts := []summaryPagePart{
		{RowIndex: 0, MessageID: "m1", Ord: 1, Part: 1, More: false},
		{RowIndex: 1, MessageID: "m2-split", Ord: 2, Part: 1, More: true},
	}
	page2Parts := []summaryPagePart{
		{RowIndex: 1, MessageID: "m2-split", Ord: 2, Part: 2, More: false},
		{RowIndex: 2, MessageID: "m3", Ord: 3, Part: 1, More: false},
	}
	page3Parts := []summaryPagePart{{RowIndex: 3, MessageID: "m4", Ord: 4, Part: 1, More: false}}
	page4Parts := []summaryPagePart{{RowIndex: 4, MessageID: "m5", Ord: 5, Part: 1, More: false}}

	var summary compactionSummary
	evictedRow := make([]bool, len(sources))
	drop := func(pageID uint64) {
		summary.Facts = slices.DeleteFunc(summary.Facts, func(item messageview.ContinuationSummaryItem) bool { return item.PageID == pageID })
	}
	applyPage := func(pageID uint64, ordRange summaryOrdRange, parts []summaryPagePart, facts []string) {
		summary = appendSummaryPage(summary, stampSummaryPage(compactionSummary{Facts: summaryItemsFromStrings(facts, 0, 0)}, ordRange, pageID), continuationSummaryTokens(32768))
		recordAcceptedPageParts(sources, parts, pageID, evictedRow)
		for i, lost := range reconcileSourceDispositions(sources, summary) {
			if lost {
				evictedRow[i] = true
			}
		}
	}

	// Merge Page 1 + Page 2 (both survive -> split source m2-split is fully summarized).
	applyPage(1, summaryOrdRange{startOrd: 1, endOrd: 2}, page1Parts, numberedLines("p1", 8))
	if disps := dispositionByID(sources); disps["m1"] != "summary_and_reference" || disps["m2-split"] != "partial_summary_and_reference" || disps["m3"] != "reference" {
		t.Fatalf("after page 1 only: %+v", disps)
	}

	applyPage(2, summaryOrdRange{startOrd: 2, endOrd: 3}, page2Parts, numberedLines("p2", 8))
	if disps := dispositionByID(sources); disps["m1"] != "summary_and_reference" || disps["m2-split"] != "summary_and_reference" || disps["m3"] != "summary_and_reference" {
		t.Fatalf("after page 1+2: %+v", disps)
	}

	// Page 1 ([1..2]) loses its facts, page 2 ([2..3]) survives.
	// m1 -> reference, m2-split -> partial_summary_and_reference, m3 -> summary_and_reference.
	drop(1)
	applyPage(3, summaryOrdRange{startOrd: 4, endOrd: 4}, page3Parts, numberedLines("p3", 8))
	if disps := dispositionByID(sources); disps["m1"] != "reference" || disps["m2-split"] != "partial_summary_and_reference" || disps["m3"] != "summary_and_reference" || disps["m4"] != "summary_and_reference" {
		t.Fatalf("after page 3 evicts page 1: %+v", disps)
	}

	// Page 2 ([2..3]) loses its facts too.
	// m1, m2-split, m3 -> all reference; m4, m5 -> summary_and_reference.
	drop(2)
	applyPage(4, summaryOrdRange{startOrd: 5, endOrd: 5}, page4Parts, numberedLines("p4", 8))
	if disps := dispositionByID(sources); disps["m1"] != "reference" || disps["m2-split"] != "reference" || disps["m3"] != "reference" || disps["m4"] != "summary_and_reference" || disps["m5"] != "summary_and_reference" {
		t.Fatalf("after page 4 evicts page 2: %+v", disps)
	}
}

func TestSummaryOversizedSingleSourceSplitAcrossThreePagesSameOrdinal(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	// Single oversized source at Ord 7 spanning 3 actual pages (all with [7,7]).
	// Page 1 returns a single fact that page 3 repeats, so that one item stands
	// for both pages.
	replies := [][]string{
		{"shared-same-ord"},
		{"p2-fact-a", "p2-fact-b"},
		{"shared-same-ord", "p3-fact-a"},
	}
	call := 0
	c := savingsCompactor(t, continuationTestSummarizer(func(context.Context, string, string, int) (string, error) {
		r := replies[call]
		call++
		return marshalSummaryReply(t, r, nil, nil), nil
	}))
	c.cfg.SummaryInputTokens = 550
	c.cfg.SummaryMessageTokens = 400
	c.cfg.ChunkMaxPerPass = 8

	rows := []ContextMessage{
		{ID: "big-7", Ord: 7, Role: string(api.MessageRoleAssistant), Content: strings.Repeat("x", 3000)},
	}
	summary, sources, _, err := c.summarizePrefix(t.Context(), SessionInfo{ID: "s-same-ord-dup"}, rows, nil)
	testutil.FailErr(t, "summarize 3-page oversized source", err)
	if call != 3 {
		t.Fatalf("calls = %d, want 3", call)
	}
	if sources[0].Disposition != "summary_and_reference" || !sources[0].SummaryComplete || !slices.Equal(sources[0].SummaryPages, []uint64{1, 2, 3}) {
		t.Fatalf("a repeated fact stopped standing for its first page: %+v", sources[0])
	}
	for _, item := range summary.Facts {
		if item.StartOrd != 7 || item.EndOrd != 7 {
			t.Fatalf("item range = [%d,%d], want [7,7]", item.StartOrd, item.EndOrd)
		}
		if item.Text == "shared-same-ord" && item.PageID != 3 {
			t.Fatalf("duplicate item PageID = %d, want 3", item.PageID)
		}
	}
}

func TestSynthesisContextSpansEveryPageWithinBudget(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	record := &messageview.Continuation{Format: messageview.ContinuationFormat, Window: 8192, ThroughOrd: 200, SummaryThroughOrd: 200,
		Summary: summaryRecord(pagedSummary(20, 8))}
	oldest, newest := record.Summary.Facts[0], record.Summary.Facts[len(record.Summary.Facts)-1]
	for _, budget := range []int{100, 300} {
		bounded := synthesisContext(record, budget)
		if bounded == nil {
			t.Fatalf("%d tokens: no earlier finding was passed", budget)
		}
		raw, err := summaryCluesJSON(bounded.Summary)
		testutil.FailErr(t, "measure passed findings", err)
		facts := bounded.Summary.Facts
		if tokenest.FromUnitCount(len(raw), tokenest.DefaultDivisor) > budget || facts[0].PageID != oldest.PageID || facts[len(facts)-1].PageID != newest.PageID {
			t.Fatalf("%d tokens: passed findings of pages %d to %d in %d bytes", budget, facts[0].PageID, facts[len(facts)-1].PageID, len(raw))
		}
		prompt, err := renderCompactionUserPrompt(t.Context(), SessionInfo{PriorContinuation: bounded}, nil)
		testutil.FailErr(t, "render page prompt", err)
		for _, fact := range facts {
			if !strings.Contains(prompt, strings.TrimSpace(fact.Text)) {
				t.Fatalf("%d tokens: the prompt lacks %q", budget, fact.Text)
			}
		}
	}
}

func TestSummaryTwoGenerationsRecomputePriorDispositionsAndCoverage(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))

	// Generation 1: two pages (m1 ord 1, m2 ord 2) whose facts fill the record.
	gen1Replies := [][]string{{longFact("g1-p1")}, {longFact("g1-p2"), longFact("g1-p2-more")}}
	gen1Call := 0
	c1 := savingsCompactor(t, continuationTestSummarizer(func(context.Context, string, string, int) (string, error) {
		r := gen1Replies[gen1Call]
		gen1Call++
		return marshalSummaryReply(t, r, nil, nil), nil
	}))
	c1.cfg.ModelContextWindow = 1024
	c1.cfg.SummaryInputTokens = 600
	c1.cfg.SummaryMessageTokens = 500
	c1.cfg.ChunkMaxPerPass = 8

	gen1Rows := []ContextMessage{
		{ID: "m1", Ord: 1, Role: string(api.MessageRoleAssistant), Content: "g1-row-1 " + strings.Repeat("a", 1391)},
		{ID: "m2", Ord: 2, Role: string(api.MessageRoleAssistant), Content: "g1-row-2 " + strings.Repeat("b", 1281)},
	}
	sum1, src1, _, err := c1.summarizePrefix(t.Context(), SessionInfo{ID: "s-two-gen"}, gen1Rows, nil)
	testutil.FailErr(t, "summarize generation 1", err)
	gen1Record := continuationFor(SessionInfo{ID: "s-two-gen"}, gen1Rows, sum1, src1, prefixGapState{}, DefaultCompactionConfig().MaxContinuationSources)
	if gen1Record.SummaryThroughOrd != 2 || len(gen1Record.Summary.Facts) != 3 {
		t.Fatalf("gen1 record = %+v", gen1Record)
	}

	// Generation 2: the prior record is input; pages 3 and 4 leave no room for page 3.
	gen2Call := 2
	c2 := savingsCompactor(t, continuationTestSummarizer(func(context.Context, string, string, int) (string, error) {
		gen2Call++
		return marshalSummaryReply(t, []string{longFact(fmt.Sprintf("g2-p%d", gen2Call))}, nil, nil), nil
	}))
	c2.cfg.ModelContextWindow = 1024
	c2.cfg.SummaryInputTokens = 600
	c2.cfg.SummaryMessageTokens = 500
	c2.cfg.ChunkMaxPerPass = 8

	gen2Rows := []ContextMessage{
		{ID: "m3", Ord: 3, Role: string(api.MessageRoleAssistant), Content: "g2-row-3 " + strings.Repeat("c", 1141)},
		{ID: "m4", Ord: 4, Role: string(api.MessageRoleAssistant), Content: "g2-row-4 " + strings.Repeat("d", 1091)},
	}
	sum2, src2, _, err := c2.summarizePrefix(t.Context(), SessionInfo{ID: "s-two-gen", PriorContinuation: gen1Record}, gen2Rows, nil)
	testutil.FailErr(t, "summarize generation 2", err)
	gen2Record := continuationFor(SessionInfo{ID: "s-two-gen", PriorContinuation: gen1Record}, gen2Rows, sum2, src2, prefixGapState{}, DefaultCompactionConfig().MaxContinuationSources)

	wantFacts := []string{gen1Replies[0][0], gen1Replies[1][0], longFact("g2-p4")}
	if !slices.Equal(summaryItemTexts(gen2Record.Summary.Facts), wantFacts) {
		t.Fatalf("gen2 facts = %v, want %v", summaryItemTexts(gen2Record.Summary.Facts), wantFacts)
	}
	disps := dispositionByID(gen2Record.Sources)
	if disps["m1"] != "summary_and_reference" || disps["m2"] != "summary_and_reference" || disps["m3"] != "reference" || disps["m4"] != "summary_and_reference" {
		t.Fatalf("gen2 dispositions = %+v, want only m3 without a summary", disps)
	}
	if gen2Record.SummaryThroughOrd != 4 {
		t.Fatalf("gen2 SummaryThroughOrd = %d, want 4", gen2Record.SummaryThroughOrd)
	}
	if gen2Record.Reason != messageview.ContinuationReasonSummarized {
		t.Fatalf("gen2 Reason = %q, want %q", gen2Record.Reason, messageview.ContinuationReasonSummarized)
	}
	// Evicted source carries explicit SummaryEvicted provenance through JSON persistence.
	raw, err := json.Marshal(gen2Record)
	testutil.FailErr(t, "marshal gen2Record", err)
	var reloaded messageview.Continuation
	testutil.FailErr(t, "unmarshal gen2Record", json.Unmarshal(raw, &reloaded))
	var evictedM2 *messageview.ContinuationSource
	for i := range reloaded.Sources {
		if reloaded.Sources[i].MessageID == "m2" {
			evictedM2 = &reloaded.Sources[i]
		}
	}
	if evictedM2 == nil || !evictedM2.SummaryEvicted {
		t.Fatalf("reloaded m2 provenance lost SummaryEvicted: %+v", reloaded.Sources)
	}
	if slices.ContainsFunc(reloaded.Sources, messageview.ContinuationSource.IsPendingReference) {
		t.Fatalf("evicted source falsely reported as pending: %+v", reloaded.Sources)
	}
	reoffered, err := prepareSynthesisPrefix(t.Context(), SessionInfo{
		PriorContinuation: &reloaded,
		ReadSource: func(_ context.Context, id string) (api.Message, bool, error) {
			return api.Message{ID: id, Role: api.MessageRoleAssistant, Content: "loaded " + id}, true, nil
		},
	}, nil, c2.cfg)
	testutil.FailErr(t, "prepareSynthesisPrefix on evicted source", err)
	if len(reoffered.prefix) != 0 {
		t.Fatalf("prepareSynthesisPrefix re-offered evicted source: %+v", reoffered)
	}
}

func TestOldestUnavailableSourceRemainsPendingUnlikeEvictedPage(t *testing.T) {
	// m1 (oldest) was never summarized or evicted (e.g., unavailable on an earlier pass),
	// while m2 was summarized. Even when m1 is not offered in this pass, it must remain
	// pending (Reason = references_only) rather than inferred as evicted.
	prior := &messageview.Continuation{
		Format:            messageview.ContinuationFormat,
		ThroughOrd:        2,
		SummaryThroughOrd: 2,
		Reason:            messageview.ContinuationReasonReferencesOnly,
		NextSummaryPageID: 2,
		Sources: []messageview.ContinuationSource{
			{MessageID: "m1", Ord: 1, Disposition: messageview.ContinuationSourceReference},
			{MessageID: "m2", Ord: 2, Disposition: "summarized", SummaryPages: []uint64{1}, SummaryComplete: true},
		},
		Summary: messageview.ContinuationSummary{
			Facts: []messageview.ContinuationSummaryItem{{Text: "m2 fact", PageID: 1, StartOrd: 2, EndOrd: 2}},
		},
	}

	// Pass where m1 is unavailable (never offered in sources) while m2 stays summarized.
	notOffered, err := applySynthesisResult(prior, compactionSummary{
		NextSummaryPageID: 2,
		Facts:             prior.Summary.Facts,
	}, nil, prefixGapState{}, DefaultCompactionConfig().MaxContinuationSources, nil)
	testutil.FailErr(t, "applySynthesisResult with unavailable oldest source", err)
	if notOffered.Reason != messageview.ContinuationReasonReferencesOnly {
		t.Fatalf("Reason = %q, want %q when oldest source was never evicted", notOffered.Reason, messageview.ContinuationReasonReferencesOnly)
	}
	if notOffered.Sources[0].SummaryEvicted {
		t.Fatalf("unavailable oldest source falsely marked SummaryEvicted: %+v", notOffered.Sources[0])
	}

	// Closing m1 transitions Reason to summarized while keeping SummaryThroughOrd at 2.
	closed, err := applySynthesisResult(notOffered, compactionSummary{
		NextSummaryPageID: 3,
		Facts: []messageview.ContinuationSummaryItem{
			{Text: "m1 fact", PageID: 2, StartOrd: 1, EndOrd: 1},
			{Text: "m2 fact", PageID: 1, StartOrd: 2, EndOrd: 2},
		},
	}, []messageview.ContinuationSource{
		{MessageID: "m1", Ord: 1, Disposition: "summarized", SummaryPages: []uint64{2}, SummaryComplete: true},
	}, prefixGapState{}, DefaultCompactionConfig().MaxContinuationSources, nil)
	testutil.FailErr(t, "applySynthesisResult closing gap", err)
	if closed.SummaryThroughOrd != 2 || closed.Reason != messageview.ContinuationReasonSummarized {
		t.Fatalf("closed = (through=%d, reason=%q), want (2, %q)", closed.SummaryThroughOrd, closed.Reason, messageview.ContinuationReasonSummarized)
	}
}
