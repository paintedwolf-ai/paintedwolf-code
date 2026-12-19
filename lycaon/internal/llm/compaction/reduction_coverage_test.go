package compaction

import (
	"context"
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
		"m1": {ID: "m1", Ord: 1, Role: api.MessageRoleAssistant, Content: "gap-one " + strings.Repeat("alpha ", 120)},
		"m2": {ID: "m2", Ord: 2, Role: api.MessageRoleAssistant, Content: "gap-two " + strings.Repeat("beta ", 120)},
		"m3": {ID: "m3", Ord: 3, Role: api.MessageRoleAssistant, Content: "new-three " + strings.Repeat("gamma ", 120)},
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
	c.cfg.SummaryInputTokens = 300
	c.cfg.SummaryRetryInputTokens = 150
	c.cfg.SummaryMessageTokens = 150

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
	}, nil)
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
