package cost

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// usd is the recorded estimate for a constant dollar amount.
func usd(v float64) *int64 {
	nano, err := USDToNano(v)
	if err != nil {
		panic(err)
	}
	return &nano
}

func TestCostSummarySplitsCoordinatorAndWorkers(t *testing.T) {
	tracker, _ := newTestTracker(t, nil)
	ctx := context.Background()
	sessionID := "parent-sess"
	childID := "child-sess"

	for _, tc := range []struct {
		sessionID string
		parentID  string
		caller    string
		usd       float64
	}{
		{sessionID, "", CallerCoordinator, 0.40},
		{sessionID, "", CallerCoordinator, 0.00},
		{childID, sessionID, CallerWorker, 0.18},
		{childID, sessionID, CallerWorker, 0.02},
	} {
		v := tc.usd
		if err := tracker.RecordUsage(ctx, UsageEvent{
			SessionID:        tc.sessionID,
			ParentSessionID:  tc.parentID,
			Caller:           tc.caller,
			PromptTokens:     100,
			EstimatedNanoUSD: usd(v),
		}); err != nil {
			testutil.FailErr(t, "tracker.RecordUsage failed", err)
		}
	}

	summary, err := tracker.Summary(ctx, api.CostScopeSession, sessionID, "")
	testutil.FailErr(t, "tracker.Summary failed", err)
	if summary.Coordinator.EstimatedNanoUsd != 400_000_000 {
		t.Fatalf("coordinator nano = %v want 400_000_000", summary.Coordinator.EstimatedNanoUsd)
	}
	if summary.Workers.EstimatedNanoUsd != 200_000_000 {
		t.Fatalf("workers nano = %v want 200_000_000", summary.Workers.EstimatedNanoUsd)
	}
	if summary.EstimatedNanoUsd != 600_000_000 {
		t.Fatalf("total nano = %v want 600_000_000", summary.EstimatedNanoUsd)
	}
	if summary.Workers.TaskCount != 1 {
		t.Fatalf("task_count = %d want 1", summary.Workers.TaskCount)
	}
}

func TestCostSummaryMixedPricingReportsUnpricedTokens(t *testing.T) {
	tracker, _ := newTestTracker(t, nil)
	ctx := context.Background()
	sessionID := "mixed-sess"

	testutil.FailErr(t, "record priced", tracker.RecordUsage(ctx, UsageEvent{
		SessionID: sessionID, Caller: CallerCoordinator,
		PromptTokens: 100, CompletionTokens: 50, EstimatedNanoUSD: usd(0.25),
	}))
	testutil.FailErr(t, "record unpriced", tracker.RecordUsage(ctx, UsageEvent{
		SessionID: sessionID, Caller: CallerCoordinator,
		PromptTokens: 700, CompletionTokens: 300, Unpriced: true,
	}))

	summary, err := tracker.Summary(ctx, api.CostScopeSession, sessionID, "")
	testutil.FailErr(t, "tracker.Summary failed", err)
	if summary.EstimateCoverage != api.CostEstimateLowerBound {
		t.Fatalf("mixed scope must be a lower bound: %+v", summary)
	}
	if summary.UnpricedTokens != 1000 {
		t.Fatalf("unpriced_tokens = %d want 1000", summary.UnpricedTokens)
	}
	if summary.EstimatedNanoUsd != 250_000_000 {
		t.Fatalf("total nano = %v want 250_000_000", summary.EstimatedNanoUsd)
	}
}

func TestCostSummaryLocalZeroDollarSessionIsPriced(t *testing.T) {
	tracker, _ := newTestTracker(t, nil)
	ctx := context.Background()
	testutil.FailErr(t, "record local", tracker.RecordUsage(ctx, UsageEvent{
		SessionID: "local-sess", Caller: CallerCoordinator,
		PromptTokens: 5000, CompletionTokens: 2000,
		EstimatedNanoUSD: usd(0), PricingSource: "local",
	}))
	summary, err := tracker.Summary(ctx, api.CostScopeSession, "local-sess", "")
	testutil.FailErr(t, "tracker.Summary failed", err)
	if summary.EstimateCoverage != api.CostEstimateComplete || summary.EstimatedNanoUsd != 0 || summary.UnpricedTokens != 0 {
		t.Fatalf("local usage must be complete at $0, not unpriced: %+v", summary)
	}
	if len(summary.PricingProvenance) != 1 || summary.PricingProvenance[0].Source != "local" {
		t.Fatalf("pricing provenance = %+v want local", summary.PricingProvenance)
	}
}

func TestCostSummaryFullyPricedHasZeroUnpricedTokens(t *testing.T) {
	tracker, _ := newTestTracker(t, nil)
	ctx := context.Background()
	testutil.FailErr(t, "record priced", tracker.RecordUsage(ctx, UsageEvent{
		SessionID: "s1", Caller: CallerCoordinator,
		PromptTokens: 100, CompletionTokens: 50, EstimatedNanoUSD: usd(0.25),
	}))
	summary, err := tracker.Summary(ctx, api.CostScopeSession, "s1", "")
	testutil.FailErr(t, "tracker.Summary failed", err)
	if summary.UnpricedTokens != 0 {
		t.Fatalf("unpriced_tokens = %d want 0", summary.UnpricedTokens)
	}
}

func TestCostSummaryTotalsInvariant(t *testing.T) {
	tracker, _ := newTestTracker(t, nil)
	ctx := context.Background()
	parent := "sess-parent"
	child := "sess-child"
	if err := tracker.RecordUsage(ctx, UsageEvent{SessionID: parent, Caller: CallerCoordinator, EstimatedNanoUSD: usd(0.11)}); err != nil {
		testutil.FailErr(t, "tracker.RecordUsage failed", err)
	}
	if err := tracker.RecordUsage(ctx, UsageEvent{SessionID: child, ParentSessionID: parent, Caller: CallerWorker, EstimatedNanoUSD: usd(0.09)}); err != nil {
		testutil.FailErr(t, "tracker.RecordUsage failed", err)
	}
	if err := tracker.RecordUsage(ctx, UsageEvent{SessionID: parent, Caller: CallerSummarizer, EstimatedNanoUSD: usd(0.02)}); err != nil {
		testutil.FailErr(t, "tracker.RecordUsage summarizer", err)
	}
	summary, err := tracker.Summary(ctx, api.CostScopeSession, parent, "")
	testutil.FailErr(t, "tracker.Summary failed", err)
	sum := summary.Coordinator.EstimatedNanoUsd + summary.Workers.EstimatedNanoUsd + summary.Summarizer.EstimatedNanoUsd
	if summary.EstimatedNanoUsd != sum {
		t.Fatalf("total %v != coordinator+workers+summarizer %v", summary.EstimatedNanoUsd, sum)
	}
	if summary.Summarizer.EstimatedNanoUsd != 20_000_000 {
		t.Fatalf("summarizer = %v want 20_000_000", summary.Summarizer.EstimatedNanoUsd)
	}
}

func TestCostSummarySplitsSummarizer(t *testing.T) {
	tracker, _ := newTestTracker(t, nil)
	ctx := context.Background()
	sessionID := "parent-sess"
	if err := tracker.RecordUsage(ctx, UsageEvent{
		SessionID: sessionID, Caller: CallerCoordinator, PromptTokens: 10, EstimatedNanoUSD: usd(0.40),
	}); err != nil {
		testutil.FailErr(t, "tracker.RecordUsage failed", err)
	}
	if err := tracker.RecordUsage(ctx, UsageEvent{
		SessionID: sessionID, Caller: CallerSummarizer, PromptTokens: 50, CompletionTokens: 5, EstimatedNanoUSD: usd(0.01),
	}); err != nil {
		testutil.FailErr(t, "tracker.RecordUsage failed", err)
	}
	if err := tracker.RecordUsage(ctx, UsageEvent{
		SessionID: sessionID, Caller: CallerSummarizer, PromptTokens: 20, EstimatedNanoUSD: usd(0.01),
	}); err != nil {
		testutil.FailErr(t, "tracker.RecordUsage failed", err)
	}
	summary, err := tracker.Summary(ctx, api.CostScopeSession, sessionID, "")
	testutil.FailErr(t, "tracker.Summary failed", err)
	if summary.Summarizer.EstimatedNanoUsd != 20_000_000 {
		t.Fatalf("summarizer nano = %v want 20_000_000", summary.Summarizer.EstimatedNanoUsd)
	}
	if summary.Summarizer.TokenTotals.Prompt != 70 {
		t.Fatalf("summarizer prompt = %d want 70", summary.Summarizer.TokenTotals.Prompt)
	}
	if summary.Coordinator.EstimatedNanoUsd != 400_000_000 {
		t.Fatalf("coordinator should stay separate: %v", summary.Coordinator.EstimatedNanoUsd)
	}
}

func TestCostSummaryEmptyWorkers(t *testing.T) {
	tracker, _ := newTestTracker(t, nil)
	v := 0.01
	if err := tracker.RecordUsage(context.Background(), UsageEvent{
		SessionID:        "sess-only",
		Caller:           CallerCoordinator,
		EstimatedNanoUSD: usd(v),
	}); err != nil {
		testutil.FailErr(t, "tracker.RecordUsage failed", err)
	}
	summary, err := tracker.Summary(context.Background(), api.CostScopeSession, "sess-only", "")
	testutil.FailErr(t, "tracker.Summary failed", err)
	if summary.Workers.EstimatedNanoUsd != 0 || summary.Workers.TokenTotals.Prompt != 0 {
		t.Fatalf("workers = %+v want zero values", summary.Workers)
	}
}

func TestCostSummaryProjectScope(t *testing.T) {
	tracker, _ := newTestTracker(t, nil)
	ctx := context.Background()
	projectID := "project-a"
	if err := tracker.RecordUsage(ctx, UsageEvent{
		SessionID: "s1", ProjectID: projectID, Caller: CallerCoordinator, EstimatedNanoUSD: usd(0.10),
	}); err != nil {
		testutil.FailErr(t, "tracker.RecordUsage failed", err)
	}
	if err := tracker.RecordUsage(ctx, UsageEvent{
		SessionID: "s2", ProjectID: projectID, ParentSessionID: "s1", Caller: CallerWorker, EstimatedNanoUSD: usd(0.05),
	}); err != nil {
		testutil.FailErr(t, "tracker.RecordUsage failed", err)
	}
	if err := tracker.RecordUsage(ctx, UsageEvent{
		SessionID: "other", ProjectID: "project-b", Caller: CallerCoordinator, EstimatedNanoUSD: usd(99),
	}); err != nil {
		testutil.FailErr(t, "tracker.RecordUsage failed", err)
	}

	summary, err := tracker.Summary(ctx, api.CostScopeProject, "", projectID)
	testutil.FailErr(t, "tracker.Summary failed", err)
	if summary.Coordinator.EstimatedNanoUsd != 100_000_000 {
		t.Fatalf("coordinator = %v", summary.Coordinator.EstimatedNanoUsd)
	}
	if summary.Workers.EstimatedNanoUsd != 50_000_000 {
		t.Fatalf("workers = %v", summary.Workers.EstimatedNanoUsd)
	}
}

func TestProjectUtilitiesExcludesSessionUsage(t *testing.T) {
	tracker, _ := newTestTracker(t, nil)
	ctx := context.Background()
	projectID := "project-a"
	for _, evt := range []UsageEvent{
		{ProjectID: projectID, Caller: CallerSummarizer, PromptTokens: 30, CompletionTokens: 5},
		{SessionID: "session-a", ProjectID: projectID, Caller: CallerSummarizer, PromptTokens: 100, CompletionTokens: 20},
		{ProjectID: "project-b", Caller: CallerSummarizer, PromptTokens: 900, CompletionTokens: 90},
	} {
		testutil.FailErr(t, "RecordUsage", tracker.RecordUsage(ctx, evt))
	}

	rollups, err := tracker.ProjectReport(ctx, projectID, ReportQuery{})
	testutil.FailErr(t, "ProjectReport", err)
	summary := rollups.ProjectUtilities
	if summary.Summarizer.TokenTotals.Prompt != 30 || summary.Summarizer.TokenTotals.Completion != 5 {
		t.Fatalf("project utility tokens = %+v", summary.Summarizer.TokenTotals)
	}
}

func TestCostSummaryPreservesPricingProvenancePerSource(t *testing.T) {
	liveAsOf := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	feedAsOf := time.Date(2025, 6, 7, 8, 9, 10, 0, time.UTC)
	summary := buildCostSummary([]UsageEvent{
		{SessionID: "session-a", Caller: CallerCoordinator, EstimatedNanoUSD: usd(0.1), PricingSource: "live", PricedAsOf: liveAsOf},
		{SessionID: "session-a", Caller: CallerCoordinator, EstimatedNanoUSD: usd(0.2), PricingSource: "models-dev", PricedAsOf: feedAsOf},
	}, UnknownCalls{})

	if len(summary.PricingProvenance) != 2 {
		t.Fatalf("pricing provenance = %+v want two sources", summary.PricingProvenance)
	}
	if got := summary.PricingProvenance[0]; got.Source != "live" || got.PricedAt == nil || !got.PricedAt.Equal(liveAsOf) {
		t.Fatalf("first pricing provenance = %+v", got)
	}
	if got := summary.PricingProvenance[1]; got.Source != "models-dev" || got.PricedAt == nil || !got.PricedAt.Equal(feedAsOf) {
		t.Fatalf("second pricing provenance = %+v", got)
	}
}

func TestProjectReportPartitionsCurrentUtilitiesAndRetiredSessions(t *testing.T) {
	tracker, sqlDB := newTestTracker(t, nil)
	ctx := context.Background()
	projectID := "project-a"
	testdbseed.InsertSession(t, sqlDB, "current", projectID)
	for _, evt := range []UsageEvent{
		{SessionID: "current", ProjectID: projectID, Caller: CallerCoordinator, EstimatedNanoUSD: usd(0.4)},
		{SessionID: "worker", ParentSessionID: "current", ProjectID: projectID, Caller: CallerWorker, EstimatedNanoUSD: usd(0.1)},
		{ProjectID: projectID, Caller: CallerSummarizer, EstimatedNanoUSD: usd(0.05)},
		{SessionID: "deleted", ProjectID: projectID, Caller: CallerCoordinator, EstimatedNanoUSD: usd(0.2)},
		{SessionID: "deleted-worker", ParentSessionID: "deleted", ProjectID: projectID, Caller: CallerWorker, EstimatedNanoUSD: usd(0.03)},
	} {
		testutil.FailErr(t, "RecordUsage", tracker.RecordUsage(ctx, evt))
	}

	report, err := tracker.ProjectReport(ctx, projectID, ReportQuery{})
	testutil.FailErr(t, "ProjectReport", err)
	if report.Summary.EstimatedNanoUsd != 780_000_000 {
		t.Fatalf("project total = %v want 780_000_000", report.Summary.EstimatedNanoUsd)
	}
	if report.Sessions[0].Cost.EstimatedNanoUsd != 500_000_000 {
		t.Fatalf("current session = %+v want 500_000_000", report.Sessions[0].Cost)
	}
	if report.ProjectUtilities.EstimatedNanoUsd != 50_000_000 {
		t.Fatalf("project utilities = %+v want 50_000_000", report.ProjectUtilities)
	}
	if report.RetiredSessions.EstimatedNanoUsd != 230_000_000 {
		t.Fatalf("retired sessions = %+v want 230_000_000", report.RetiredSessions)
	}
	parts := report.Sessions[0].Cost.EstimatedNanoUsd + report.ProjectUtilities.EstimatedNanoUsd + report.RetiredSessions.EstimatedNanoUsd
	if report.Summary.EstimatedNanoUsd != parts {
		t.Fatalf("project total %v does not reconcile with lanes %v", report.Summary.EstimatedNanoUsd, parts)
	}
}

func assertCostSummaryReconciles(t *testing.T, label string, s api.CostSummary) {
	t.Helper()
	var refresh api.CostBreakdown
	if s.CacheRefresh != nil {
		refresh = *s.CacheRefresh
	}
	wantNano := s.Coordinator.EstimatedNanoUsd + s.Workers.EstimatedNanoUsd +
		s.Summarizer.EstimatedNanoUsd + refresh.EstimatedNanoUsd
	if s.EstimatedNanoUsd != wantNano {
		t.Fatalf("%s: total nano %d != role buckets sum %d", label, s.EstimatedNanoUsd, wantNano)
	}
	wantPrompt := s.Coordinator.TokenTotals.Prompt + s.Workers.TokenTotals.Prompt +
		s.Summarizer.TokenTotals.Prompt + refresh.TokenTotals.Prompt
	wantCompletion := s.Coordinator.TokenTotals.Completion + s.Workers.TokenTotals.Completion +
		s.Summarizer.TokenTotals.Completion + refresh.TokenTotals.Completion
	wantCacheRead := s.Coordinator.TokenTotals.CacheRead + s.Workers.TokenTotals.CacheRead +
		s.Summarizer.TokenTotals.CacheRead + refresh.TokenTotals.CacheRead
	wantCacheWrite := s.Coordinator.TokenTotals.CacheWrite + s.Workers.TokenTotals.CacheWrite +
		s.Summarizer.TokenTotals.CacheWrite + refresh.TokenTotals.CacheWrite
	if s.TokenTotals.Prompt != wantPrompt || s.TokenTotals.Completion != wantCompletion ||
		s.TokenTotals.CacheRead != wantCacheRead || s.TokenTotals.CacheWrite != wantCacheWrite {
		t.Fatalf("%s: token totals %+v do not reconcile with buckets", label, s.TokenTotals)
	}
}

func TestCostSummaryAndProjectReportCacheRefreshMixedCallers(t *testing.T) {
	tracker, sqlDB := newTestTracker(t, nil)
	ctx := context.Background()
	projectID := "project-refresh"
	rootID := "root-sess"
	childID := "child-sess"
	refreshOnlyID := "refresh-only-sess"
	testdbseed.InsertSession(t, sqlDB, rootID, projectID)
	testdbseed.InsertChildSession(t, sqlDB, childID, rootID)
	testdbseed.InsertSession(t, sqlDB, refreshOnlyID, projectID)

	for _, evt := range []UsageEvent{
		{
			SessionID: rootID, ProjectID: projectID, Caller: CallerCoordinator,
			PromptTokens: 1000, CompletionTokens: 100, EstimatedNanoUSD: usd(0.40),
		},
		{
			SessionID: childID, ParentSessionID: rootID, ProjectID: projectID, Caller: CallerWorker,
			PromptTokens: 500, CompletionTokens: 50, EstimatedNanoUSD: usd(0.10),
		},
		{
			SessionID: rootID, ProjectID: projectID, Caller: CallerSummarizer,
			PromptTokens: 200, CompletionTokens: 20, EstimatedNanoUSD: usd(0.02),
		},
		{
			SessionID: rootID, ProjectID: projectID, Caller: CallerCacheRefresh,
			CacheReadInputTokens: 4000, CacheSavingsNanoUSD: 1_000_000, EstimatedNanoUSD: usd(0.03),
		},
		{
			SessionID: childID, ParentSessionID: rootID, ProjectID: projectID, Caller: CallerCacheRefresh,
			CacheReadInputTokens: 6000, CacheSavingsNanoUSD: 2_000_000, EstimatedNanoUSD: usd(0.05),
		},
		{
			SessionID: refreshOnlyID, ProjectID: projectID, Caller: CallerCacheRefresh,
			CacheReadInputTokens: 3000, CacheSavingsNanoUSD: 500_000, EstimatedNanoUSD: usd(0.04),
		},
	} {
		testutil.FailErr(t, "RecordUsage", tracker.RecordUsage(ctx, evt))
	}

	// Root session summary: every priced refresh contributes once to CacheRefresh,
	// leaving Summarizer and Workers.TaskCount unchanged.
	rootSummary, err := tracker.Summary(ctx, api.CostScopeSession, rootID, "")
	testutil.FailErr(t, "root session summary", err)
	assertCostSummaryReconciles(t, "root session", rootSummary)
	if rootSummary.EstimatedNanoUsd != 600_000_000 {
		t.Fatalf("root total = %d want 600_000_000", rootSummary.EstimatedNanoUsd)
	}
	if rootSummary.Coordinator.EstimatedNanoUsd != 400_000_000 ||
		rootSummary.Workers.EstimatedNanoUsd != 100_000_000 ||
		rootSummary.Summarizer.EstimatedNanoUsd != 20_000_000 ||
		rootSummary.CacheRefresh == nil || rootSummary.CacheRefresh.EstimatedNanoUsd != 80_000_000 {
		t.Fatalf("unexpected root buckets: coord=%d workers=%d summarizer=%d refresh=%+v",
			rootSummary.Coordinator.EstimatedNanoUsd, rootSummary.Workers.EstimatedNanoUsd,
			rootSummary.Summarizer.EstimatedNanoUsd, rootSummary.CacheRefresh)
	}
	if rootSummary.Workers.TaskCount != 1 {
		t.Fatalf("worker task_count = %d want 1 (cache_refresh must not inflate worker count)", rootSummary.Workers.TaskCount)
	}
	if rootSummary.TokenTotals.CacheRead != 10000 || rootSummary.CacheRefresh.TokenTotals.CacheRead != 10000 {
		t.Fatalf("root cache_read = %d refresh=%+v want 10000", rootSummary.TokenTotals.CacheRead, rootSummary.CacheRefresh)
	}
	if rootSummary.EstimateCoverage != api.CostEstimateComplete {
		t.Fatalf("root coverage = %s want complete", rootSummary.EstimateCoverage)
	}
	rootEv := CostEventFromSummary(rootSummary)
	if rootEv.Scope != rootSummary.Scope || rootEv.SessionID != rootSummary.SessionID ||
		rootEv.EstimatedNanoUsd != 600_000_000 ||
		rootEv.Coordinator.EstimatedNanoUsd != 400_000_000 ||
		rootEv.Workers.EstimatedNanoUsd != 100_000_000 || rootEv.Workers.TaskCount != 1 ||
		rootEv.Summarizer.EstimatedNanoUsd != 20_000_000 ||
		rootEv.CacheRefresh == nil || rootEv.CacheRefresh.EstimatedNanoUsd != 80_000_000 ||
		rootEv.CacheRefresh.TokenTotals.CacheRead != 10000 ||
		rootEv.TokenTotals.CacheRead != 10000 {
		t.Fatalf("CostEventFromSummary(rootSummary) did not preserve distinct components: %+v", rootEv)
	}

	// Refresh-only session: Summarizer remains 0 (no invented summarizer spend),
	// Workers.TaskCount remains 0, and CostEventFromSummary preserves CacheRefresh.
	refreshOnly, err := tracker.Summary(ctx, api.CostScopeSession, refreshOnlyID, "")
	testutil.FailErr(t, "refresh-only session summary", err)
	assertCostSummaryReconciles(t, "refresh-only session", refreshOnly)
	if refreshOnly.EstimatedNanoUsd != 40_000_000 ||
		refreshOnly.Coordinator.EstimatedNanoUsd != 0 ||
		refreshOnly.Workers.EstimatedNanoUsd != 0 ||
		refreshOnly.Workers.TaskCount != 0 ||
		refreshOnly.Summarizer.EstimatedNanoUsd != 0 ||
		refreshOnly.CacheRefresh == nil || refreshOnly.CacheRefresh.EstimatedNanoUsd != 40_000_000 {
		t.Fatalf("refresh-only summary = %+v want 40_000_000 solely in cache_refresh", refreshOnly)
	}
	ev := CostEventFromSummary(refreshOnly)
	if ev.CacheRefresh == nil || ev.CacheRefresh.EstimatedNanoUsd != 40_000_000 || ev.Summarizer.EstimatedNanoUsd != 0 {
		t.Fatalf("CostEventFromSummary did not preserve distinct cache_refresh: %+v", ev)
	}

	// Child session summary: child refresh contributes once in CacheRefresh and reconciles cleanly.
	childSummary, err := tracker.Summary(ctx, api.CostScopeSession, childID, "")
	testutil.FailErr(t, "child session summary", err)
	assertCostSummaryReconciles(t, "child session", childSummary)
	if childSummary.EstimatedNanoUsd != 50_000_000 || childSummary.Summarizer.EstimatedNanoUsd != 0 ||
		childSummary.CacheRefresh == nil || childSummary.CacheRefresh.EstimatedNanoUsd != 50_000_000 ||
		childSummary.Workers.TaskCount != 0 {
		t.Fatalf("child summary = %+v want 50_000_000 in cache_refresh, 0 summarizer, 0 worker tasks", childSummary)
	}

	// Project report: both root and refresh-only sessions contribute once without inflating worker counts.
	report, err := tracker.ProjectReport(ctx, projectID, ReportQuery{})
	testutil.FailErr(t, "ProjectReport", err)
	assertCostSummaryReconciles(t, "project summary", report.Summary)
	if report.Summary.EstimatedNanoUsd != 640_000_000 ||
		report.Summary.Summarizer.EstimatedNanoUsd != 20_000_000 ||
		report.Summary.CacheRefresh == nil || report.Summary.CacheRefresh.EstimatedNanoUsd != 120_000_000 {
		t.Fatalf("project summary = %+v want total 640M, summarizer 20M, cache_refresh 120M", report.Summary)
	}
	if len(report.Sessions) != 2 {
		t.Fatalf("project sessions len = %d want 2", len(report.Sessions))
	}
	byID := make(map[string]api.CostSummary, len(report.Sessions))
	for _, row := range report.Sessions {
		assertCostSummaryReconciles(t, "project session "+row.Session.ID, row.Cost)
		byID[row.Session.ID] = row.Cost
	}
	if byID[rootID].EstimatedNanoUsd != 600_000_000 || byID[rootID].Workers.TaskCount != 1 ||
		byID[rootID].Summarizer.EstimatedNanoUsd != 20_000_000 ||
		byID[rootID].CacheRefresh == nil || byID[rootID].CacheRefresh.EstimatedNanoUsd != 80_000_000 {
		t.Fatalf("project root row = %+v", byID[rootID])
	}
	if byID[refreshOnlyID].EstimatedNanoUsd != 40_000_000 || byID[refreshOnlyID].Workers.TaskCount != 0 ||
		byID[refreshOnlyID].Summarizer.EstimatedNanoUsd != 0 ||
		byID[refreshOnlyID].CacheRefresh == nil || byID[refreshOnlyID].CacheRefresh.EstimatedNanoUsd != 40_000_000 {
		t.Fatalf("project refresh-only row = %+v", byID[refreshOnlyID])
	}
}

func TestCostSummaryCacheRefreshUnpricedAndUnknown(t *testing.T) {
	tracker, _ := newTestTracker(t, nil)
	ctx := context.Background()

	// Case A: Unpriced cache_refresh alone is reported as unpriced (not $0 priced) with 0 summarizer.
	sessUnpriced := "sess-refresh-unpriced"
	testutil.FailErr(t, "record unpriced refresh", tracker.RecordUsage(ctx, UsageEvent{
		SessionID: sessUnpriced, Caller: CallerCacheRefresh,
		PromptTokens: 200, CompletionTokens: 0, Unpriced: true,
	}))
	sumA, err := tracker.Summary(ctx, api.CostScopeSession, sessUnpriced, "")
	testutil.FailErr(t, "summary unpriced", err)
	assertCostSummaryReconciles(t, "unpriced refresh", sumA)
	if sumA.EstimateCoverage != api.CostEstimateUnpriced || sumA.Priced() || sumA.UnpricedTokens != 200 ||
		sumA.EstimatedNanoUsd != 0 || sumA.Summarizer.TokenTotals.Prompt != 0 ||
		sumA.CacheRefresh == nil || sumA.CacheRefresh.TokenTotals.Prompt != 200 {
		t.Fatalf("unpriced refresh summary = %+v want unpriced 200 tokens in cache_refresh only", sumA)
	}

	// Case B: Priced coordinator + unpriced cache_refresh reports lower_bound without corrupting priced USD.
	testutil.FailErr(t, "record priced coord", tracker.RecordUsage(ctx, UsageEvent{
		SessionID: sessUnpriced, Caller: CallerCoordinator,
		PromptTokens: 100, CompletionTokens: 20, EstimatedNanoUSD: usd(0.25),
	}))
	sumB, err := tracker.Summary(ctx, api.CostScopeSession, sessUnpriced, "")
	testutil.FailErr(t, "summary mixed", err)
	assertCostSummaryReconciles(t, "mixed refresh", sumB)
	if sumB.EstimateCoverage != api.CostEstimateLowerBound || sumB.EstimatedNanoUsd != 250_000_000 ||
		sumB.UnpricedTokens != 200 || sumB.Summarizer.EstimatedNanoUsd != 0 {
		t.Fatalf("mixed refresh summary = %+v want lower_bound $0.25 + 200 unpriced", sumB)
	}

	// Case C: Unknown charged cache_refresh call surfaces in unknown counts and lower_bound coverage.
	sessUnknown := "sess-refresh-unknown"
	testutil.FailErr(t, "record priced coord", tracker.RecordUsage(ctx, UsageEvent{
		SessionID: sessUnknown, Caller: CallerCoordinator,
		PromptTokens: 100, EstimatedNanoUSD: usd(0.10),
	}))
	testutil.FailErr(t, "begin unknown refresh", tracker.BeginCall(ctx, UsageEvent{
		ID: "call-refresh-unknown", SessionID: sessUnknown,
		ProviderID: "anthropic", Model: "claude-sonnet-4-6", Caller: CallerCacheRefresh,
	}))
	testutil.FailErr(t, "mark unknown refresh", tracker.MarkCallUnknown(ctx, "call-refresh-unknown"))
	sumC, err := tracker.Summary(ctx, api.CostScopeSession, sessUnknown, "")
	testutil.FailErr(t, "summary unknown", err)
	assertCostSummaryReconciles(t, "unknown refresh", sumC)
	if sumC.EstimateCoverage != api.CostEstimateLowerBound || sumC.UnknownCalls != 1 ||
		sumC.UnknownChargedCalls != 1 || sumC.EstimatedNanoUsd != 100_000_000 {
		t.Fatalf("unknown refresh summary = %+v want lower_bound with 1 unknown charged call and $0.10", sumC)
	}
}
