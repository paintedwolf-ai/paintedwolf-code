package compaction

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/pkg/api"
)

type sourceCoverageSummarizer struct {
	seen  map[string]bool
	calls int
}

func (s *sourceCoverageSummarizer) Summarize(_ context.Context, _, input string, _ int) (string, error) {
	s.calls++
	for i := range 100 {
		id := fmt.Sprintf("source-window-%03d", i)
		if strings.Contains(input, id) {
			s.seen[id] = true
		}
	}
	return llmtest.SummaryJSON("Accepted observations from the captured page.")
}

func TestSynthesisCoverageDoesNotDependOnTheRecoveryHintBudget(t *testing.T) {
	summary := &sourceCoverageSummarizer{seen: make(map[string]bool)}
	c := savingsCompactor(t, summary)
	c.cfg.MessageSlice = 100
	var rows []ContextMessage
	for i := range 200 {
		rows = append(rows, ContextMessage{ID: fmt.Sprintf("source-%d", i), Ord: int64(i + 1), Role: "assistant",
			Content: fmt.Sprintf("source-window-%03d %s", i, strings.Repeat("recorded clue ", 20))})
	}
	rows = append(rows, ContextMessage{ID: "request", Ord: 201, Role: "user", Content: "Continue.", ContextPinned: true})
	info := SessionInfo{LatestUserRequestID: "request"}
	_, report, err := c.Baseline().Compact(t.Context(), info, rows, 1)
	testutil.FailErr(t, "capture baseline page", err)
	if !report.SessionCompacted || len(report.SynthesisSources) != 100 || len(report.Continuation.Sources) != c.cfg.MaxContinuationSources {
		t.Fatalf("source page and recovery hints were not independently bounded: sources=%d hints=%d", len(report.SynthesisSources), len(report.Continuation.Sources))
	}
	apiRows := ContextMessagesToAPI(report.SynthesisSources, ContextMessagesToAPI(rows, nil))
	enriched, err := c.EnrichContinuation(t.Context(), info, apiRows, report.Continuation, nil)
	testutil.FailErr(t, "enrich complete captured page", err)
	if len(summary.seen) != 100 || enriched.SummaryThroughOrd != 100 || summary.calls > c.cfg.ChunkMaxPerPass {
		t.Fatalf("synthesis skipped sources or exceeded its work budget: seen=%d through=%d calls=%d", len(summary.seen), enriched.SummaryThroughOrd, summary.calls)
	}
	for _, row := range apiRows {
		if row.ID == "request" || row.Role == api.MessageRoleUser {
			t.Fatal("synthesis captured a pinned instruction")
		}
	}
}

func TestEnrichmentOffersPriorReferencesFirstAndBoundsContiguousCoverage(t *testing.T) {
	canonical := map[string]api.Message{
		"m1": {ID: "m1", Ord: 1, Role: api.MessageRoleAssistant, Content: "gap-one recorded observation."},
		"m2": {ID: "m2", Ord: 2, Role: api.MessageRoleAssistant, Content: "gap-two recorded observation."},
		"m3": {ID: "m3", Ord: 3, Role: api.MessageRoleAssistant, Content: "new-three recorded observation."},
	}
	var offeredOrder []string
	c := savingsCompactor(t, continuationTestSummarizer(func(_ context.Context, _, input string, _ int) (string, error) {
		for _, tag := range []string{"gap-one", "gap-two", "new-three"} {
			if strings.Contains(input, tag) {
				offeredOrder = append(offeredOrder, tag)
			}
		}
		return llmtest.SummaryJSON("Synthesized page.")
	}))
	c.cfg.ChunkMaxPerPass = 1
	c.cfg.SummaryInputTokens = 900
	c.cfg.SummaryRetryInputTokens = 600
	c.cfg.SummaryMessageTokens = 500

	prior := &messageview.Continuation{
		Format:     messageview.ContinuationFormat,
		ThroughOrd: 3,
		Reason:     messageview.ContinuationReasonReferencesOnly,
		Sources: []messageview.ContinuationSource{
			{MessageID: "m1", Ord: 1, Disposition: messageview.ContinuationSourceReference},
			{MessageID: "m2", Ord: 2, Disposition: messageview.ContinuationSourceReference},
			{MessageID: "m3", Ord: 3, Disposition: messageview.ContinuationSourceReference},
		},
	}
	info := SessionInfo{
		ReadSource: func(_ context.Context, messageID string) (api.Message, bool, error) {
			row, ok := canonical[messageID]
			return row, ok, nil
		},
	}

	// Pass 1: bounded to 1 call, offers prior m1 ahead of newly removed m3.
	first, err := c.EnrichContinuation(t.Context(), info, []api.Message{canonical["m3"]}, prior, nil)
	testutil.FailErr(t, "first bounded enrichment", err)
	if len(offeredOrder) != 1 || offeredOrder[0] != "gap-one" {
		t.Fatalf("prior reference was not offered oldest-first ahead of removed rows: offered=%v", offeredOrder)
	}
	if first.SummaryThroughOrd != 1 || first.Reason != messageview.ContinuationReasonReferencesOnly {
		t.Fatalf("first pass coverage = %d reason=%q, want 1 / %q", first.SummaryThroughOrd, first.Reason, messageview.ContinuationReasonReferencesOnly)
	}

	// Summarizing a later row while an earlier gap remains must not advance SummaryThroughOrd past the gap.
	gapped, err := applySynthesisResult(first, priorSummary(first), []messageview.ContinuationSource{
		{MessageID: "m3", Ord: 3, Disposition: messageview.ContinuationSourceSummary},
	}, first.UnsummarizedGapOrd, defaultMaxContinuationSources, nil)
	testutil.FailErr(t, "apply later source behind gap", err)
	if gapped.SummaryThroughOrd != 1 || gapped.Reason != messageview.ContinuationReasonReferencesOnly {
		t.Fatalf("gap hidden by later source: summary_through=%d reason=%q", gapped.SummaryThroughOrd, gapped.Reason)
	}

	// Pass 2: finishes remaining gap m2, advancing contiguous coverage across m2 and already-summarized m3.
	c.cfg.ChunkMaxPerPass = 4
	finished, err := c.EnrichContinuation(t.Context(), info, nil, gapped, nil)
	testutil.FailErr(t, "finish remaining referenced gap", err)
	if finished.SummaryThroughOrd != 3 || finished.Reason != messageview.ContinuationReasonSummarized {
		t.Fatalf("finished coverage = %d reason=%q, want 3 / %q", finished.SummaryThroughOrd, finished.Reason, messageview.ContinuationReasonSummarized)
	}
}

func TestDeletedReferencedSourceReceivesTypedDispositionAndUnblocksCoverage(t *testing.T) {
	canonical := map[string]api.Message{
		"m3": {ID: "m3", Ord: 3, Role: api.MessageRoleAssistant, Content: "live-three"},
	}
	calls := 0
	c := savingsCompactor(t, continuationTestSummarizer(func(_ context.Context, _, input string, _ int) (string, error) {
		calls++
		if strings.Contains(input, "m1") {
			t.Error("deleted referenced source was offered to summarizer")
		}
		return llmtest.SummaryJSON("Synthesized live source.")
	}))
	info := SessionInfo{
		ReadSource: func(_ context.Context, messageID string) (api.Message, bool, error) {
			row, ok := canonical[messageID]
			return row, ok, nil
		},
	}

	// Mixed case: m1 deleted, m2 already summarized, m3 live.
	prior := &messageview.Continuation{
		Format:     messageview.ContinuationFormat,
		ThroughOrd: 3,
		Reason:     messageview.ContinuationReasonReferencesOnly,
		Sources: []messageview.ContinuationSource{
			{MessageID: "m1", Ord: 1, Disposition: messageview.ContinuationSourceReference},
			{MessageID: "m2", Ord: 2, Disposition: messageview.ContinuationSourceSummary},
			{MessageID: "m3", Ord: 3, Disposition: messageview.ContinuationSourceReference},
		},
	}
	enriched, err := c.EnrichContinuation(t.Context(), info, nil, prior, nil)
	testutil.FailErr(t, "enrich with deleted referenced source", err)
	if enriched.Sources[0].Disposition != messageview.ContinuationSourceDeleted {
		t.Fatalf("deleted source disposition = %q, want %q", enriched.Sources[0].Disposition, messageview.ContinuationSourceDeleted)
	}
	if enriched.SummaryThroughOrd != 3 || enriched.Reason != messageview.ContinuationReasonSummarized || calls != 1 {
		t.Fatalf("coverage = %d reason=%q calls=%d, want 3 / %q / 1", enriched.SummaryThroughOrd, enriched.Reason, calls, messageview.ContinuationReasonSummarized)
	}

	// Deleted-only case: settles with zero model calls.
	calls = 0
	onlyDeleted := &messageview.Continuation{
		Format:     messageview.ContinuationFormat,
		ThroughOrd: 2,
		Reason:     messageview.ContinuationReasonReferencesOnly,
		Sources: []messageview.ContinuationSource{
			{MessageID: "m1", Ord: 1, Disposition: messageview.ContinuationSourceReference},
			{MessageID: "m2", Ord: 2, Disposition: messageview.ContinuationSourceSummary},
		},
	}
	settled, err := c.EnrichContinuation(t.Context(), info, nil, onlyDeleted, nil)
	testutil.FailErr(t, "settle deleted-only referenced source", err)
	if calls != 0 || settled.Sources[0].Disposition != messageview.ContinuationSourceDeleted ||
		settled.SummaryThroughOrd != 2 || settled.Reason != messageview.ContinuationReasonSummarized {
		t.Fatalf("deleted-only settlement failed: calls=%d disp=%q through=%d reason=%q",
			calls, settled.Sources[0].Disposition, settled.SummaryThroughOrd, settled.Reason)
	}
}

func TestContinuationSourceCapHonorsConfiguredBudgetAndRetainsUnsummarizedGaps(t *testing.T) {
	cfg := DefaultCompactionConfig()
	if cfg.MaxContinuationSources <= 0 {
		t.Fatalf("bundled MaxContinuationSources = %d, want positive", cfg.MaxContinuationSources)
	}
	bad := cfg
	bad.MaxContinuationSources = -1
	if _, err := NormalizeConfig(bad); err == nil {
		t.Fatal("NormalizeConfig accepted negative max_continuation_sources")
	}

	var current []messageview.ContinuationSource
	current = append(current,
		messageview.ContinuationSource{MessageID: "gap-1", Ord: 1, Disposition: messageview.ContinuationSourceReference},
		messageview.ContinuationSource{MessageID: "gap-2", Ord: 2, Disposition: messageview.ContinuationSourceReference},
	)
	for i := 3; i <= 20; i++ {
		current = append(current, messageview.ContinuationSource{
			MessageID:   fmt.Sprintf("sum-%02d", i),
			Ord:         int64(i),
			Disposition: messageview.ContinuationSourceSummary,
		})
	}
	capped := mergeContinuationSources(nil, current, 6)
	if len(capped) != 6 {
		t.Fatalf("mergeContinuationSources cap = %d, want configured budget 6", len(capped))
	}
	kept := make(map[string]bool, len(capped))
	for _, src := range capped {
		kept[src.MessageID] = true
	}
	if !kept["gap-1"] || !kept["gap-2"] {
		t.Fatalf("bounded merge evicted unsummarized reference gaps ahead of summarized rows: %+v", capped)
	}
}

func roundTripContinuation(t *testing.T, record *messageview.Continuation) *messageview.Continuation {
	t.Helper()
	raw, err := json.Marshal(record)
	testutil.FailErr(t, "marshal continuation", err)
	var reloaded messageview.Continuation
	testutil.FailErr(t, "unmarshal continuation", json.Unmarshal(raw, &reloaded))
	return &reloaded
}

func TestOmittedUnsummarizedSourcesPreventFalseAdvanceAndRecoverAfterReload(t *testing.T) {
	canonical := []api.Message{
		{ID: "m1", Ord: 1, Role: api.MessageRoleAssistant, Content: "gap-01 observation."},
		{ID: "m2", Ord: 2, Role: api.MessageRoleAssistant, Content: "gap-02 observation."},
		{ID: "m3", Ord: 3, Role: api.MessageRoleAssistant, Content: "rec-03 observation."},
		{ID: "m4", Ord: 4, Role: api.MessageRoleAssistant, Content: "rec-04 observation."},
		{ID: "m5", Ord: 5, Role: api.MessageRoleAssistant, Content: "rec-05 observation."},
		{ID: "m6", Ord: 6, Role: api.MessageRoleAssistant, Content: "rec-06 observation."},
	}
	readRange := func(_ context.Context, afterOrd, throughOrd int64, limit int) ([]api.Message, int64, error) {
		var out []api.Message
		for _, msg := range canonical {
			if msg.Ord <= afterOrd || msg.Ord > throughOrd {
				continue
			}
			if limit > 0 && len(out) >= limit {
				return out, msg.Ord, nil
			}
			out = append(out, msg)
		}
		return out, 0, nil
	}

	// Case 1: recorded details fill capContinuationSources (cap=4) before older
	// unsummarized rows m1 and m2.
	var removed []ContextMessage
	var sources []messageview.ContinuationSource
	for _, msg := range canonical {
		removed = append(removed, ContextMessage{ID: msg.ID, Ord: msg.Ord, Role: string(msg.Role), Content: msg.Content})
		src := messageview.ContinuationSource{MessageID: msg.ID, Ord: msg.Ord, Disposition: messageview.ContinuationSourceReference}
		if msg.Ord >= 3 {
			src.Conclusion = "recorded conclusion"
		}
		sources = append(sources, src)
	}
	capped := roundTripContinuation(t, continuationFor(SessionInfo{}, removed, compactionSummary{}, sources, ErrNoLiteProvider, 0, 4))
	if len(capped.Sources) != 4 || capped.UnsummarizedGapOrd != 1 || capped.SummaryThroughOrd != 0 || capped.Reason != messageview.ContinuationReasonReferencesOnly {
		t.Fatalf("capped baseline = len=%d gap=%d through=%d reason=%q", len(capped.Sources), capped.UnsummarizedGapOrd, capped.SummaryThroughOrd, capped.Reason)
	}
	for _, src := range capped.Sources {
		if src.MessageID == "m1" || src.MessageID == "m2" {
			t.Fatalf("expected recorded details to displace m1/m2 from cap=4, got %+v", capped.Sources)
		}
	}

	// Without canonical range recovery, summarizing retained m3..m6 must not advance
	// SummaryThroughOrd across the omitted older rows m1..m2.
	var summarizedRetained []messageview.ContinuationSource
	for _, src := range capped.Sources {
		src.Disposition = messageview.ContinuationSourceSummary
		summarizedRetained = append(summarizedRetained, src)
	}
	held, err := applySynthesisResult(capped, compactionSummary{Facts: []string{"m3..m6"}}, summarizedRetained, capped.UnsummarizedGapOrd, 4, nil)
	testutil.FailErr(t, "apply retained-only summary behind omitted gap", err)
	if held.SummaryThroughOrd != 0 || held.UnsummarizedGapOrd != 1 || held.Reason != messageview.ContinuationReasonReferencesOnly {
		t.Fatalf("watermark advanced across omitted older gap: through=%d gap=%d reason=%q", held.SummaryThroughOrd, held.UnsummarizedGapOrd, held.Reason)
	}

	// With ReadSourcesAfter, bounded enrichment recovers m1..m2 after persisted reload
	// and converges to full summarized coverage.
	var seen []string
	c := savingsCompactor(t, continuationTestSummarizer(func(_ context.Context, _, input string, _ int) (string, error) {
		for _, tag := range []string{"gap-01", "gap-02", "rec-03", "rec-04", "rec-05", "rec-06"} {
			if strings.Contains(input, tag) {
				seen = append(seen, tag)
			}
		}
		return llmtest.SummaryJSON("Recovered omitted rows.")
	}))
	c.cfg.MaxContinuationSources = 4
	recovered, err := c.EnrichContinuation(t.Context(), SessionInfo{ReadSourcesAfter: readRange}, nil, roundTripContinuation(t, held), nil)
	testutil.FailErr(t, "recover omitted older sources", err)
	if recovered.SummaryThroughOrd != 6 || recovered.UnsummarizedGapOrd != 0 || recovered.Reason != messageview.ContinuationReasonSummarized {
		t.Fatalf("recovered coverage = through=%d gap=%d reason=%q", recovered.SummaryThroughOrd, recovered.UnsummarizedGapOrd, recovered.Reason)
	}
	if len(seen) < 2 || seen[0] != "gap-01" || seen[1] != "gap-02" {
		t.Fatalf("omitted older rows were not recovered first: seen=%v", seen)
	}

	// Case 2: more plain outstanding sources (6) than cap (4), persisted reload
	// across passes: summarizing retained m1..m4 advances only to 4, a later row
	// cannot jump across omitted m5..m6, and range recovery finishes m5..m6.
	var plainSources []messageview.ContinuationSource
	for _, msg := range canonical {
		plainSources = append(plainSources, messageview.ContinuationSource{MessageID: msg.ID, Ord: msg.Ord, Disposition: messageview.ContinuationSourceReference})
	}
	overCap := roundTripContinuation(t, continuationFor(SessionInfo{}, removed, compactionSummary{}, plainSources, ErrNoLiteProvider, 0, 4))
	if len(overCap.Sources) != 4 || overCap.UnsummarizedGapOrd != 5 || overCap.SummaryThroughOrd != 0 {
		t.Fatalf("over-cap baseline = len=%d gap=%d through=%d", len(overCap.Sources), overCap.UnsummarizedGapOrd, overCap.SummaryThroughOrd)
	}
	var firstFour []messageview.ContinuationSource
	for _, src := range overCap.Sources {
		src.Disposition = messageview.ContinuationSourceSummary
		firstFour = append(firstFour, src)
	}
	afterFirst, err := applySynthesisResult(overCap, compactionSummary{Facts: []string{"m1..m4"}}, firstFour, overCap.UnsummarizedGapOrd, 4, nil)
	testutil.FailErr(t, "summarize retained m1..m4", err)
	afterFirst = roundTripContinuation(t, afterFirst)
	if afterFirst.SummaryThroughOrd != 4 || afterFirst.UnsummarizedGapOrd != 5 || afterFirst.Reason != messageview.ContinuationReasonReferencesOnly {
		t.Fatalf("after first four = through=%d gap=%d reason=%q", afterFirst.SummaryThroughOrd, afterFirst.UnsummarizedGapOrd, afterFirst.Reason)
	}
	// Summarizing a later row m7 without resolving omitted m5..m6 must hold at 4.
	withLater := continuationFor(SessionInfo{PriorContinuation: afterFirst},
		[]ContextMessage{{ID: "m7", Ord: 7, Role: "assistant", Content: "later"}},
		priorSummary(afterFirst),
		[]messageview.ContinuationSource{{MessageID: "m7", Ord: 7, Disposition: messageview.ContinuationSourceSummary}},
		nil, afterFirst.UnsummarizedGapOrd, 4)
	if withLater.SummaryThroughOrd != 4 || withLater.UnsummarizedGapOrd != 5 || withLater.Reason != messageview.ContinuationReasonReferencesOnly {
		t.Fatalf("later row jumped across omitted m5..m6: through=%d gap=%d reason=%q", withLater.SummaryThroughOrd, withLater.UnsummarizedGapOrd, withLater.Reason)
	}
	// Canonical range recovery finishes omitted m5..m6 on the reloaded record.
	seen = nil
	final, err := c.EnrichContinuation(t.Context(), SessionInfo{ReadSourcesAfter: readRange}, nil, afterFirst, nil)
	testutil.FailErr(t, "recover omitted m5..m6", err)
	if final.SummaryThroughOrd != 6 || final.UnsummarizedGapOrd != 0 || final.Reason != messageview.ContinuationReasonSummarized {
		t.Fatalf("final over-cap recovery = through=%d gap=%d reason=%q", final.SummaryThroughOrd, final.UnsummarizedGapOrd, final.Reason)
	}
	if len(seen) != 2 || seen[0] != "rec-05" || seen[1] != "rec-06" {
		t.Fatalf("expected only omitted m5..m6 to be synthesized, got seen=%v", seen)
	}
}
