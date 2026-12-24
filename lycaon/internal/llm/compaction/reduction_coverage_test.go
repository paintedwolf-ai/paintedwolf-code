package compaction

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/pkg/api"
)

type sourceCoverageSummarizer struct{ calls int }

func (s *sourceCoverageSummarizer) Summarize(context.Context, string, string, int) (string, error) {
	s.calls++
	return llmtest.SummaryJSON(fmt.Sprintf("Accepted observation %d.", s.calls))
}

func requireAcceptedRange(t *testing.T, record *messageview.Continuation, start, end int64) {
	t.Helper()
	for _, fact := range record.Summary.Facts {
		if fact.PageID > 0 && fact.StartOrd == start && fact.EndOrd == end {
			return
		}
	}
	t.Fatalf("expected an accepted page spanning %d..%d, got %+v", start, end, record.Summary.Facts)
}

func TestSynthesisCoverageDoesNotDependOnTheRecoveryHintBudget(t *testing.T) {
	summary := &sourceCoverageSummarizer{}
	c := savingsCompactor(t, summary)
	c.cfg.MessageSlice = 100
	var rows []ContextMessage
	for i := range 200 {
		rows = append(rows, ContextMessage{ID: fmt.Sprintf("source-%d", i), Ord: int64(i + 1), Role: "assistant",
			Content: fmt.Sprintf("source-window-%03d %s", i, strings.Repeat("recorded clue ", 20))})
	}
	rows = append(rows, ContextMessage{ID: "request", Ord: 201, Role: "user", Content: "Continue.", ContextPinned: true})
	allAPI := ContextMessagesToAPI(rows, nil)
	info := SessionInfo{
		LatestUserRequestID: "request",
		ReadSourcesAfter: func(_ context.Context, afterOrd, throughOrd int64, limit int) ([]api.Message, int64, error) {
			var out []api.Message
			for _, msg := range allAPI {
				if msg.Ord <= afterOrd || msg.Ord > throughOrd {
					continue
				}
				if limit > 0 && len(out) >= limit {
					return out, msg.Ord, nil
				}
				out = append(out, msg)
			}
			return out, 0, nil
		},
	}
	_, report, err := c.Baseline().Compact(t.Context(), info, rows, 1)
	testutil.FailErr(t, "capture baseline page", err)
	if !report.SessionCompacted || len(report.SynthesisSources) != 100 || len(report.Continuation.Sources) != c.cfg.MaxContinuationSources {
		t.Fatalf("source page and recovery hints were not independently bounded: sources=%d hints=%d", len(report.SynthesisSources), len(report.Continuation.Sources))
	}
	apiRows := ContextMessagesToAPI(report.SynthesisSources, allAPI)
	enriched, err := c.EnrichContinuation(t.Context(), info, apiRows, report.Continuation, nil)
	testutil.FailErr(t, "enrich complete captured page", err)
	covered := map[int64]bool{}
	for _, fact := range enriched.Summary.Facts {
		if fact.PageID == 0 {
			t.Fatalf("missing page identity for %+v", fact)
		}
		for ord := fact.StartOrd; ord <= fact.EndOrd; ord++ {
			covered[ord] = true
		}
	}
	for _, row := range apiRows {
		if !covered[row.Ord] {
			t.Fatalf("missing source ordinal %d in %+v", row.Ord, enriched.Summary.Facts)
		}
	}
	if enriched.SummaryThroughOrd != apiRows[len(apiRows)-1].Ord || enriched.UnsummarizedGapOrd != 0 || summary.calls > c.cfg.ChunkMaxPerPass {
		t.Fatalf("synthesis coverage through=%d gap=%d calls=%d", enriched.SummaryThroughOrd, enriched.UnsummarizedGapOrd, summary.calls)
	}
	// A full page of newer references must not erase the summary watermark.
	info.PriorContinuation = enriched
	_, next, err := c.Baseline().Compact(t.Context(), info, rows[100:], 1)
	testutil.FailErr(t, "extend captured page", err)
	if !next.SessionCompacted || next.Continuation.ThroughOrd <= enriched.ThroughOrd ||
		next.Continuation.SummaryThroughOrd != enriched.SummaryThroughOrd || len(next.Continuation.Sources) > c.cfg.MaxContinuationSources {
		t.Fatal("extending coverage lost the retained summary source or exceeded the hint budget")
	}
	for _, row := range apiRows {
		if row.ID == "request" || row.Role == api.MessageRoleUser {
			t.Fatal("synthesis captured a pinned instruction")
		}
	}
}

func TestEnrichmentOffersPriorReferencesFirstAndBoundsContiguousCoverage(t *testing.T) {
	canonical := map[string]api.Message{
		"m1": {ID: "m1", Ord: 1, Role: api.MessageRoleAssistant, Content: strings.Repeat("A long first observation. ", 240)},
		"m2": {ID: "m2", Ord: 2, Role: api.MessageRoleAssistant, Content: "gap-two recorded observation."},
		"m3": {ID: "m3", Ord: 3, Role: api.MessageRoleAssistant, Content: "new-three recorded observation."},
	}
	c := savingsCompactor(t, &sourceCoverageSummarizer{})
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
	requireAcceptedRange(t, first, 1, 1)
	if first.SummaryThroughOrd != 1 || first.Reason != messageview.ContinuationReasonReferencesOnly {
		t.Fatalf("first pass coverage = %d reason=%q, want 1 / %q", first.SummaryThroughOrd, first.Reason, messageview.ContinuationReasonReferencesOnly)
	}

	// Summarizing a later row while an earlier gap remains must not advance SummaryThroughOrd past the gap.
	gapped, err := applySynthesisResult(first, priorSummary(first), []messageview.ContinuationSource{
		{MessageID: "m3", Ord: 3, Disposition: messageview.ContinuationSourceSummary},
	}, prefixGapState{unreadGapOrd: first.UnsummarizedGapOrd}, DefaultCompactionConfig().MaxContinuationSources, nil)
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
		"m2": {ID: "m2", Ord: 2, Role: api.MessageRoleUser, Kind: api.MessageKindWorkflowBoundary},
	}
	calls := 0
	c := savingsCompactor(t, continuationTestSummarizer(func(_ context.Context, _, _ string, _ int) (string, error) {
		calls++
		return llmtest.SummaryJSON("Synthesized live source.")
	}))
	info := SessionInfo{
		ReadSource: func(_ context.Context, messageID string) (api.Message, bool, error) {
			row, ok := canonical[messageID]
			return row, ok, nil
		},
	}

	// Mixed case: m1 deleted, m2 excluded, m3 live.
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
	enriched, err := c.EnrichContinuation(t.Context(), info, nil, prior, nil)
	testutil.FailErr(t, "enrich with deleted referenced source", err)
	requireAcceptedRange(t, enriched, 3, 3)
	for _, src := range enriched.Sources[:2] {
		if !src.IsTerminalReference() || src.IsPendingReference() || src.SummaryEvicted {
			t.Fatalf("terminal source retained invalid state: %+v", src)
		}
	}
	if enriched.Sources[1].Disposition != messageview.ContinuationSourceExcluded {
		t.Fatalf("present excluded source incorrectly classified: %+v", enriched.Sources[1])
	}
	if enriched.Sources[0].Disposition != messageview.ContinuationSourceDeleted {
		t.Fatalf("deleted source disposition = %q, want %q", enriched.Sources[0].Disposition, messageview.ContinuationSourceDeleted)
	}
	if enriched.SummaryThroughOrd != 3 || enriched.Reason != messageview.ContinuationReasonSummarized || calls != 1 {
		t.Fatalf("coverage = %d reason=%q calls=%d, want 3 / %q / 1", enriched.SummaryThroughOrd, enriched.Reason, calls, messageview.ContinuationReasonSummarized)
	}

	// Terminal rows settle without a model call.
	calls = 0
	onlyDeleted := &messageview.Continuation{
		Format:     messageview.ContinuationFormat,
		ThroughOrd: 2,
		Reason:     messageview.ContinuationReasonReferencesOnly,
		Sources: []messageview.ContinuationSource{
			{MessageID: "m1", Ord: 1, Disposition: messageview.ContinuationSourceReference},
			{MessageID: "m2", Ord: 2, Disposition: messageview.ContinuationSourceReference},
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
	capped := capContinuationSources(mergeAllContinuationSources(nil, current), 6, 0)
	if len(capped) != 6 {
		t.Fatalf("capContinuationSources cap = %d, want configured budget 6", len(capped))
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
	capped := roundTripContinuation(t, continuationFor(SessionInfo{}, removed, compactionSummary{}, sources, ErrNoLiteProvider, prefixGapState{}, 4))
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
	held, err := applySynthesisResult(capped, compactionSummary{Facts: []messageview.ContinuationSummaryItem{{Text: "m3..m6", StartOrd: 3, EndOrd: 6}}}, summarizedRetained, prefixGapState{unreadGapOrd: capped.UnsummarizedGapOrd}, 4, nil)
	testutil.FailErr(t, "apply retained-only summary behind omitted gap", err)
	if held.SummaryThroughOrd != 0 || held.UnsummarizedGapOrd != 1 || held.Reason != messageview.ContinuationReasonReferencesOnly {
		t.Fatalf("watermark advanced across omitted older gap: through=%d gap=%d reason=%q", held.SummaryThroughOrd, held.UnsummarizedGapOrd, held.Reason)
	}

	// With ReadSourcesAfter, bounded enrichment recovers m1..m2 after persisted reload
	// and converges to full summarized coverage.
	c := savingsCompactor(t, &sourceCoverageSummarizer{})
	c.cfg.MaxContinuationSources = 4
	recovered, err := c.EnrichContinuation(t.Context(), SessionInfo{ReadSourcesAfter: readRange}, nil, roundTripContinuation(t, held), nil)
	testutil.FailErr(t, "recover omitted older sources", err)
	if recovered.SummaryThroughOrd != 6 || recovered.UnsummarizedGapOrd != 0 || recovered.Reason != messageview.ContinuationReasonSummarized {
		t.Fatalf("recovered coverage = through=%d gap=%d reason=%q", recovered.SummaryThroughOrd, recovered.UnsummarizedGapOrd, recovered.Reason)
	}
	requireAcceptedRange(t, recovered, 1, 2)
	// Case 2: more plain outstanding sources (6) than cap (4), persisted reload
	// across passes: summarizing retained m1..m4 advances only to 4, a later row
	// cannot jump across omitted m5..m6, and range recovery finishes m5..m6.
	var plainSources []messageview.ContinuationSource
	for _, msg := range canonical {
		plainSources = append(plainSources, messageview.ContinuationSource{MessageID: msg.ID, Ord: msg.Ord, Disposition: messageview.ContinuationSourceReference})
	}
	overCap := roundTripContinuation(t, continuationFor(SessionInfo{}, removed, compactionSummary{}, plainSources, ErrNoLiteProvider, prefixGapState{}, 4))
	if len(overCap.Sources) != 4 || overCap.UnsummarizedGapOrd != 5 || overCap.SummaryThroughOrd != 0 {
		t.Fatalf("over-cap baseline = len=%d gap=%d through=%d", len(overCap.Sources), overCap.UnsummarizedGapOrd, overCap.SummaryThroughOrd)
	}
	var firstFour []messageview.ContinuationSource
	for _, src := range overCap.Sources {
		src.Disposition = messageview.ContinuationSourceSummary
		firstFour = append(firstFour, src)
	}
	afterFirst, err := applySynthesisResult(overCap, compactionSummary{Facts: []messageview.ContinuationSummaryItem{{Text: "m1..m4", StartOrd: 1, EndOrd: 4}}}, firstFour, prefixGapState{unreadGapOrd: overCap.UnsummarizedGapOrd}, 4, nil)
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
		nil, prefixGapState{unreadGapOrd: afterFirst.UnsummarizedGapOrd}, 4)
	if withLater.SummaryThroughOrd != 4 || withLater.UnsummarizedGapOrd != 5 || withLater.Reason != messageview.ContinuationReasonReferencesOnly {
		t.Fatalf("later row jumped across omitted m5..m6: through=%d gap=%d reason=%q", withLater.SummaryThroughOrd, withLater.UnsummarizedGapOrd, withLater.Reason)
	}
	// Canonical range recovery finishes omitted m5..m6 on the reloaded record.

	final, err := c.EnrichContinuation(t.Context(), SessionInfo{ReadSourcesAfter: readRange}, nil, afterFirst, nil)
	testutil.FailErr(t, "recover omitted m5..m6", err)
	if final.SummaryThroughOrd != 6 || final.UnsummarizedGapOrd != 0 || final.Reason != messageview.ContinuationReasonSummarized {
		t.Fatalf("final over-cap recovery = through=%d gap=%d reason=%q", final.SummaryThroughOrd, final.UnsummarizedGapOrd, final.Reason)
	}
	requireAcceptedRange(t, final, 5, 6)
}

func TestGapScanDistinguishesExcludedRowsFromDeletionAndAdvancesBounded(t *testing.T) {
	const pageSize, scanPages = 8, 3
	const targetOrd = int64(scanPages*pageSize + 3)
	canonical := []api.Message{
		{ID: "excluded-1", Ord: 1, Role: api.MessageRoleUser, Kind: api.MessageKindWorkflowBoundary, Content: "workflow boundary"},
	}
	for ord := int64(3); ord < targetOrd; ord++ {
		canonical = append(canonical, api.Message{
			ID:      fmt.Sprintf("wb-%03d", ord),
			Ord:     ord,
			Role:    api.MessageRoleUser,
			Kind:    api.MessageKindWorkflowBoundary,
			Content: "workflow boundary",
		})
	}
	canonical = append(canonical, api.Message{
		ID:      "missing-target",
		Ord:     targetOrd,
		Role:    api.MessageRoleAssistant,
		Content: "target-message observation",
	})

	pagesRead := 0
	readRange := func(_ context.Context, afterOrd, throughOrd int64, limit int) ([]api.Message, int64, error) {
		pagesRead++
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

	priorExcl := &messageview.Continuation{
		Format:             messageview.ContinuationFormat,
		ThroughOrd:         3,
		UnsummarizedGapOrd: 1,
		Reason:             messageview.ContinuationReasonReferencesOnly,
		Sources: []messageview.ContinuationSource{
			{MessageID: "excluded-1", Ord: 1, Disposition: messageview.ContinuationSourceReference},
			{MessageID: "deleted-2", Ord: 2, Disposition: messageview.ContinuationSourceReference},
		},
	}
	c := savingsCompactor(t, continuationTestSummarizer(func(_ context.Context, _, _ string, _ int) (string, error) {
		t.Fatal("excluded/deleted-only scan should not invoke summarizer")
		return "", nil
	}))
	c.cfg.MessageSlice = pageSize
	c.cfg.MaxContinuationSources = pageSize
	c.cfg.ChunkMaxPerPass = scanPages
	settledExcl, err := c.EnrichContinuation(t.Context(), SessionInfo{ReadSourcesAfter: readRange}, nil, priorExcl, nil)
	testutil.FailErr(t, "settle excluded and deleted retained references", err)
	disps := make(map[string]string, len(settledExcl.Sources))
	for _, src := range settledExcl.Sources {
		disps[src.MessageID] = src.Disposition
	}
	if disps["excluded-1"] != messageview.ContinuationSourceExcluded || disps["deleted-2"] != messageview.ContinuationSourceDeleted {
		t.Fatalf("expected excluded-1=%q and deleted-2=%q, got %v",
			messageview.ContinuationSourceExcluded, messageview.ContinuationSourceDeleted, disps)
	}
	if settledExcl.SummaryThroughOrd != 3 || settledExcl.UnsummarizedGapOrd != 0 || settledExcl.Reason != messageview.ContinuationReasonSummarized {
		t.Fatalf("excluded retained reference blocked coverage: through=%d gap=%d reason=%q",
			settledExcl.SummaryThroughOrd, settledExcl.UnsummarizedGapOrd, settledExcl.Reason)
	}

	// The eligible row lies beyond one full scan budget.
	pagesRead = 0
	summary := &sourceCoverageSummarizer{}
	c = savingsCompactor(t, summary)
	c.cfg.MessageSlice = pageSize
	c.cfg.MaxContinuationSources = pageSize
	c.cfg.ChunkMaxPerPass = scanPages
	priorLong := &messageview.Continuation{
		Format:             messageview.ContinuationFormat,
		ThroughOrd:         targetOrd,
		SummaryThroughOrd:  2,
		UnsummarizedGapOrd: 3,
		Reason:             messageview.ContinuationReasonReferencesOnly,
	}
	pass1, err := c.EnrichContinuation(t.Context(), SessionInfo{ReadSourcesAfter: readRange}, nil, priorLong, nil)
	testutil.FailErr(t, "pass 1 bounded excluded scan", err)
	if pagesRead != scanPages || pass1.SummaryThroughOrd <= priorLong.SummaryThroughOrd ||
		pass1.UnsummarizedGapOrd != pass1.SummaryThroughOrd+1 || pass1.Reason != messageview.ContinuationReasonReferencesOnly || summary.calls != 0 {
		t.Fatalf("pass 1 bounded scan = pages=%d through=%d gap=%d reason=%q synth=%v",
			pagesRead, pass1.SummaryThroughOrd, pass1.UnsummarizedGapOrd, pass1.Reason, summary.calls)
	}
	pass2, err := c.EnrichContinuation(t.Context(), SessionInfo{ReadSourcesAfter: readRange}, nil, roundTripContinuation(t, pass1), nil)
	testutil.FailErr(t, "pass 2 reach gap after excluded pages", err)
	requireAcceptedRange(t, pass2, targetOrd, targetOrd)
	if pass2.SummaryThroughOrd != targetOrd || pass2.UnsummarizedGapOrd != 0 ||
		pass2.Reason != messageview.ContinuationReasonSummarized || summary.calls != 1 {
		t.Fatalf("pass 2 gap recovery = through=%d gap=%d reason=%q synth=%v",
			pass2.SummaryThroughOrd, pass2.UnsummarizedGapOrd, pass2.Reason, summary.calls)
	}
}

func TestGapScanPreservesToolGroupAcrossRawPageBoundary(t *testing.T) {
	// Place 79 excluded workflow-boundary rows (ord 1..79), an empty assistant
	// tool-call message right at the raw page boundary (ord 80), and its tool
	// result on the next raw page (ord 81).
	var canonical []api.Message
	for ord := int64(1); ord <= 79; ord++ {
		canonical = append(canonical, api.Message{
			ID:      fmt.Sprintf("wb-%02d", ord),
			Ord:     ord,
			Role:    api.MessageRoleUser,
			Kind:    api.MessageKindWorkflowBoundary,
			Content: "workflow boundary",
		})
	}
	canonical = append(canonical,
		api.Message{
			ID:        "tool-call-80",
			Ord:       80,
			Role:      api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{{ID: "call-boundary-80", Name: "read", Args: map[string]any{"path": "a.go"}}},
		},
		api.Message{
			ID:         "tool-res-81",
			Ord:        81,
			Role:       api.MessageRoleTool,
			Content:    "boundary-tool-output-81",
			ToolResult: &api.ToolResult{ToolCallID: "call-boundary-80", Tool: "read", Content: "boundary-tool-output-81"},
		},
	)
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

	c := savingsCompactor(t, &sourceCoverageSummarizer{})
	c.cfg.MessageSlice = 80
	prior := roundTripContinuation(t, &messageview.Continuation{
		Format:             messageview.ContinuationFormat,
		ThroughOrd:         81,
		UnsummarizedGapOrd: 1,
		Reason:             messageview.ContinuationReasonReferencesOnly,
	})
	enriched, err := c.EnrichContinuation(t.Context(), SessionInfo{ReadSourcesAfter: readRange}, nil, prior, nil)
	testutil.FailErr(t, "enrich tool group across raw page boundary", err)
	requireAcceptedRange(t, enriched, 80, 81)
	if enriched.SummaryThroughOrd != 81 || enriched.UnsummarizedGapOrd != 0 || enriched.Reason != messageview.ContinuationReasonSummarized {
		t.Fatalf("incomplete boundary group: %+v", enriched)
	}
	foundCall := false
	for _, src := range enriched.Sources {
		if src.MessageID == "tool-call-80" && src.Disposition == messageview.ContinuationSourceSummary {
			foundCall = true
		}
	}
	if !foundCall {
		t.Fatalf("empty assistant tool-call row at page boundary was not retained as summarized: %+v", enriched.Sources)
	}
}

func TestGapScanConvergesPastWithdrawnAndUnansweredCallsBeyondScanBudget(t *testing.T) {
	cases := []struct {
		name  string
		first api.Message
	}{
		{
			name: "withdrawn_unanswered_call_at_cursor",
			first: api.Message{
				ID:          "withdrawn-call-1",
				Ord:         1,
				Role:        api.MessageRoleAssistant,
				DraftStatus: api.DraftStatusWithdrawn,
				ToolCalls:   []api.ToolCall{{ID: "withdrawn-tc-1", Name: "read", Args: map[string]any{"path": "a.go"}}},
			},
		},
		{
			name: "genuinely_unanswered_call_at_cursor",
			first: api.Message{
				ID:        "orphan-call-1",
				Ord:       1,
				Role:      api.MessageRoleAssistant,
				ToolCalls: []api.ToolCall{{ID: "orphan-tc-1", Name: "read", Args: map[string]any{"path": "b.go"}}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const pageSize, scanPages = 5, 3
			const targetOrd = int64(pageSize*scanPages + 2)
			canonical := []api.Message{tc.first}
			for ord := int64(2); ord < targetOrd; ord++ {
				canonical = append(canonical, api.Message{
					ID:      fmt.Sprintf("wb-%03d", ord),
					Ord:     ord,
					Role:    api.MessageRoleUser,
					Kind:    api.MessageKindWorkflowBoundary,
					Content: "workflow boundary",
				})
			}
			canonical = append(canonical, api.Message{
				ID:      "eligible",
				Ord:     targetOrd,
				Role:    api.MessageRoleAssistant,
				Content: "eligible tail observation",
			})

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

			summary := &sourceCoverageSummarizer{}
			c := savingsCompactor(t, summary)
			c.cfg.MessageSlice = pageSize
			c.cfg.MaxContinuationSources = pageSize
			c.cfg.ChunkMaxPerPass = scanPages
			prior := roundTripContinuation(t, &messageview.Continuation{
				Format:             messageview.ContinuationFormat,
				ThroughOrd:         targetOrd,
				UnsummarizedGapOrd: 1,
				Sources:            []messageview.ContinuationSource{{MessageID: tc.first.ID, Ord: tc.first.Ord, Disposition: messageview.ContinuationSourceReference}},
				Reason:             messageview.ContinuationReasonReferencesOnly,
			})

			// Exhaust lookahead on the unanswered call.
			pass1, err := c.EnrichContinuation(t.Context(), SessionInfo{ReadSourcesAfter: readRange}, nil, prior, nil)
			testutil.FailErr(t, "pass 1 bounded advance", err)
			if len(pass1.Sources) == 0 || pass1.Sources[0].Disposition != messageview.ContinuationSourceExcluded || pass1.SummaryThroughOrd == 0 || pass1.UnsummarizedGapOrd != pass1.SummaryThroughOrd+1 ||
				pass1.Reason != messageview.ContinuationReasonReferencesOnly || summary.calls != 0 {
				t.Fatalf("pass 1 stalled at cursor: through=%d gap=%d reason=%q calls=%d",
					pass1.SummaryThroughOrd, pass1.UnsummarizedGapOrd, pass1.Reason, summary.calls)
			}

			// Reload and resume from the unread cursor.
			pass2, err := c.EnrichContinuation(t.Context(), SessionInfo{ReadSourcesAfter: readRange}, nil, roundTripContinuation(t, pass1), nil)
			testutil.FailErr(t, "pass 2 converge after reload", err)
			requireAcceptedRange(t, pass2, targetOrd, targetOrd)
			if summary.calls != 1 || pass2.SummaryThroughOrd != targetOrd || pass2.UnsummarizedGapOrd != 0 ||
				pass2.Reason != messageview.ContinuationReasonSummarized {
				t.Fatalf("pass 2 did not converge: through=%d gap=%d reason=%q calls=%d",
					pass2.SummaryThroughOrd, pass2.UnsummarizedGapOrd, pass2.Reason, summary.calls)
			}
		})
	}
}

func TestSparseCaptureWithoutRangeReaderPreservesGapAfterReload(t *testing.T) {
	c := savingsCompactor(t, continuationTestSummarizer(func(_ context.Context, _, _ string, _ int) (string, error) {
		return llmtest.SummaryJSON("Synthesized sparse rows.")
	}))
	// Reloaded continuation has gap 5..6 omitted (UnsummarizedGapOrd=5, ThroughOrd=7).
	// Passing sparse rows 4 and 7 without ReadSourcesAfter spans endpoints [4, 7]
	// yet omits 5 and 6, so the gap must be preserved and SummaryThroughOrd must stop at 4.
	prior := roundTripContinuation(t, &messageview.Continuation{
		Format:             messageview.ContinuationFormat,
		SummaryThroughOrd:  3,
		ThroughOrd:         7,
		UnsummarizedGapOrd: 5,
		Reason:             messageview.ContinuationReasonReferencesOnly,
		Sources: []messageview.ContinuationSource{
			{MessageID: "m4", Ord: 4, Disposition: messageview.ContinuationSourceReference},
			{MessageID: "m7", Ord: 7, Disposition: messageview.ContinuationSourceReference},
		},
	})
	sparse := []api.Message{
		{ID: "m4", Ord: 4, Role: api.MessageRoleAssistant, Content: "row 4"},
		{ID: "m7", Ord: 7, Role: api.MessageRoleAssistant, Content: "row 7"},
	}
	enriched, err := c.EnrichContinuation(t.Context(), SessionInfo{}, sparse, prior, nil)
	testutil.FailErr(t, "enrich sparse rows without range reader", err)
	if enriched.SummaryThroughOrd != 4 || enriched.UnsummarizedGapOrd != 5 || enriched.Reason != messageview.ContinuationReasonReferencesOnly {
		t.Fatalf("sparse endpoints falsely cleared omitted gap: through=%d gap=%d reason=%q",
			enriched.SummaryThroughOrd, enriched.UnsummarizedGapOrd, enriched.Reason)
	}
}

func TestReductionCoveragePreservesEvidenceAndZeroReplayCallsAfterReload(t *testing.T) {
	// Keep bundled call and source limits unchanged; derive fixture size from them.
	defaults := DefaultCompactionConfig()
	rowsPerPage := max(1, defaults.SummaryInputTokens/defaults.SummaryMessageTokens)
	rowCount := max(defaults.MaxContinuationSources+40, (defaults.ChunkMaxPerPass+3)*rowsPerPage+defaults.KeepRecentMessages)
	var rows []ContextMessage
	for i := range rowCount {
		ord := int64(i + 1)
		msg := ContextMessage{
			ID:      fmt.Sprintf("cov-%03d", i+1),
			Ord:     ord,
			Role:    "assistant",
			Content: fmt.Sprintf("Coverage observation %03d: %s", i+1, strings.Repeat("module invariant detail ", 260)),
		}
		if i >= rowCount-defaults.MaxContinuationSources {
			msg.EvidenceHandles = []string{fmt.Sprintf("command#cov-%03d", i+1)}
		}
		rows = append(rows, msg)
	}
	rows = append(rows, ContextMessage{ID: "request", Ord: int64(rowCount + 1), Role: "user", Content: "Continue.", ContextPinned: true})
	allAPI := ContextMessagesToAPI(rows, nil)
	byID := make(map[string]api.Message, len(allAPI))
	for _, msg := range allAPI {
		byID[msg.ID] = msg
	}
	readRange := func(_ context.Context, afterOrd, throughOrd int64, limit int) ([]api.Message, int64, error) {
		var out []api.Message
		for _, msg := range allAPI {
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
	info := SessionInfo{
		LatestUserRequestID: "request",
		ReadSource: func(_ context.Context, messageID string) (api.Message, bool, error) {
			row, ok := byID[messageID]
			return row, ok, nil
		},
		ReadSourcesAfter: readRange,
	}

	makeCompactor := func(sum *sourceCoverageSummarizer) *SimpleCompactor {
		cfg := DefaultCompactionConfig()
		cfg.MessageSlice = rowCount
		return NewSimpleCompactor(cfg, sum)
	}

	// 1. Uninterrupted multi-pass enrichment baseline across enough baseline
	// reduction pages so total synthesis work exceeds ChunkMaxPerPass without
	// changing call or source limits.
	baseSum := &sourceCoverageSummarizer{}
	baseC := makeCompactor(baseSum)
	wantThroughOrd := int64((defaults.ChunkMaxPerPass + 2) * rowsPerPage)
	curRows := rows
	var baseReport CompactionReport
	var err error
	var prevThroughOrd int64
	for step := 0; step < rowCount; step++ {
		stepInfo := info
		stepInfo.PriorContinuation = baseReport.Continuation
		var nextRows []ContextMessage
		nextRows, baseReport, err = baseC.Baseline().Compact(t.Context(), stepInfo, curRows, 1)
		testutil.FailErr(t, fmt.Sprintf("baseline compact page %d", step+1), err)
		if !baseReport.SessionCompacted || baseReport.Continuation == nil {
			t.Fatalf("expected baseline session compaction page %d, got %+v", step+1, baseReport)
		}
		if baseReport.Continuation.ThroughOrd <= prevThroughOrd {
			t.Fatalf("baseline compact page %d made no coverage progress: %d -> %d", step+1, prevThroughOrd, baseReport.Continuation.ThroughOrd)
		}
		prevThroughOrd = baseReport.Continuation.ThroughOrd
		curRows = nextRows
		if baseReport.Continuation.ThroughOrd >= wantThroughOrd {
			break
		}
	}
	if baseReport.Continuation.ThroughOrd < wantThroughOrd {
		t.Fatalf("baseline ThroughOrd = %d, want >= %d", baseReport.Continuation.ThroughOrd, wantThroughOrd)
	}
	if len(baseReport.Continuation.Sources) > defaults.MaxContinuationSources {
		t.Fatalf("baseline sources = %d, exceeds limit %d", len(baseReport.Continuation.Sources), defaults.MaxContinuationSources)
	}
	maxEnrichPasses := 1 + int(baseReport.Continuation.ThroughOrd)/max(1, defaults.ChunkMaxPerPass)
	baseCont := baseReport.Continuation
	for pass := 0; pass < maxEnrichPasses && baseCont.Reason != messageview.ContinuationReasonSummarized; pass++ {
		prevSummary := baseCont.SummaryThroughOrd
		baseCont, err = baseC.EnrichContinuation(t.Context(), info, nil, baseCont, nil)
		testutil.FailErr(t, fmt.Sprintf("baseline enrich pass %d", pass), err)
		if baseCont.SummaryThroughOrd < prevSummary || (baseCont.SummaryThroughOrd == prevSummary && baseCont.Reason != messageview.ContinuationReasonSummarized) {
			t.Fatalf("baseline enrich pass %d made no progress: through=%d reason=%q", pass, baseCont.SummaryThroughOrd, baseCont.Reason)
		}
	}
	if baseCont.Reason != messageview.ContinuationReasonSummarized ||
		baseCont.SummaryThroughOrd != baseCont.ThroughOrd ||
		baseCont.UnsummarizedGapOrd != 0 {
		t.Fatalf("baseline did not settle cleanly: %+v", baseCont)
	}
	if baseSum.calls <= defaults.ChunkMaxPerPass {
		t.Fatalf("fixture should span multiple passes (>%d calls), got %d", defaults.ChunkMaxPerPass, baseSum.calls)
	}

	// 2. Persisted reload after Pass 1 must resume from proven coverage with
	// zero additional calls for already-summarized rows, preserve retained
	// evidence handles under MaxContinuationSources, and spend 0 calls on replay.
	recSum := &sourceCoverageSummarizer{}
	recC := makeCompactor(recSum)
	pass1, err := recC.EnrichContinuation(t.Context(), info, nil, baseReport.Continuation, nil)
	testutil.FailErr(t, "pass 1 enrich", err)
	pass1Calls := recSum.calls
	if pass1Calls == 0 || pass1Calls > defaults.ChunkMaxPerPass {
		t.Fatalf("pass 1 calls = %d, want in [1..%d]", pass1Calls, defaults.ChunkMaxPerPass)
	}
	reloaded := roundTripContinuation(t, pass1)
	recCont := reloaded
	for pass := 1; pass < maxEnrichPasses && recCont.Reason != messageview.ContinuationReasonSummarized; pass++ {
		prevSummary := recCont.SummaryThroughOrd
		recCont, err = recC.EnrichContinuation(t.Context(), info, nil, recCont, nil)
		testutil.FailErr(t, fmt.Sprintf("recovered enrich pass %d", pass), err)
		if recCont.SummaryThroughOrd < prevSummary || (recCont.SummaryThroughOrd == prevSummary && recCont.Reason != messageview.ContinuationReasonSummarized) {
			t.Fatalf("recovered enrich pass %d made no progress: through=%d reason=%q", pass, recCont.SummaryThroughOrd, recCont.Reason)
		}
		recCont = roundTripContinuation(t, recCont)
	}
	if recSum.calls != baseSum.calls {
		t.Fatalf("recovered total calls = %d, want uninterrupted baseline %d", recSum.calls, baseSum.calls)
	}
	if recCont.ThroughOrd != baseCont.ThroughOrd ||
		recCont.SummaryThroughOrd != baseCont.SummaryThroughOrd ||
		recCont.UnsummarizedGapOrd != 0 ||
		recCont.Reason != messageview.ContinuationReasonSummarized {
		t.Fatalf("recovered continuation diverged from baseline:\n got=%+v\nwant=%+v", recCont, baseCont)
	}
	if len(recCont.Sources) > defaults.MaxContinuationSources || len(recCont.Sources) != len(baseCont.Sources) {
		t.Fatalf("recovered sources = %d, want %d (limit %d)", len(recCont.Sources), len(baseCont.Sources), defaults.MaxContinuationSources)
	}
	// Verify every retained source matches its canonical row's exact handles and
	// the uninterrupted baseline's retained coverage, with no duplicates or reordering.
	var prevOrd int64
	retainedWithHandles := 0
	for i, src := range recCont.Sources {
		if src.Ord <= prevOrd {
			t.Fatalf("continuation sources out of order or duplicated: ord %d after %d", src.Ord, prevOrd)
		}
		prevOrd = src.Ord
		canon, ok := byID[src.MessageID]
		if !ok || canon.Ord != src.Ord {
			t.Fatalf("retained source %+v does not match canonical row", src)
		}
		if !slices.Equal(src.Handles, canon.EvidenceHandles) {
			t.Fatalf("retained source %s handles = %v, want canonical %v", src.MessageID, src.Handles, canon.EvidenceHandles)
		}
		if len(canon.EvidenceHandles) > 0 {
			retainedWithHandles++
		}
		wantSrc := baseCont.Sources[i]
		if src.MessageID != wantSrc.MessageID || src.Ord != wantSrc.Ord || src.Disposition != wantSrc.Disposition || !slices.Equal(src.Handles, wantSrc.Handles) {
			t.Fatalf("retained source %d diverged from baseline:\n got=%+v\nwant=%+v", i, src, wantSrc)
		}
	}
	if retainedWithHandles == 0 {
		t.Fatal("positive control failed: expected retained sources with canonical evidence handles")
	}

	// Replaying EnrichContinuation on the already-summarized reloaded record spends 0 calls.
	callsBeforeReplay := recSum.calls
	replayed, err := recC.EnrichContinuation(t.Context(), info, nil, roundTripContinuation(t, recCont), nil)
	testutil.FailErr(t, "replay settled continuation", err)
	if recSum.calls != callsBeforeReplay {
		t.Fatalf("same-coverage replay spent %d extra calls, want 0", recSum.calls-callsBeforeReplay)
	}
	if replayed.SummaryThroughOrd != recCont.SummaryThroughOrd || replayed.Reason != messageview.ContinuationReasonSummarized {
		t.Fatalf("replay altered settled continuation: %+v", replayed)
	}
}
