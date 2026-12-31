package scan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/pagecursor"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func makeSyntheticLedgerEntries(start, count int) []api.FindingLedgerEntry {
	entries := make([]api.FindingLedgerEntry, count)
	for i := range count {
		idx := start + i
		entries[i] = api.FindingLedgerEntry{
			Finding: api.SecurityFinding{
				RuleID: fmt.Sprintf("rule-%05d", idx),
				Level:  api.FindingLevelHigh,
				Fingerprints: api.SecurityFindingFingerprints{
					Primary: fmt.Sprintf("fp-%05d", idx),
				},
			},
			State:     api.FindingLedgerOpen,
			ScannerID: "sast-a",
		}
	}
	return entries
}

func TestCollectLedgerExportPagesPreventsRepeatedCursorLoops(t *testing.T) {
	t.Run("immediate repeated cursor", func(t *testing.T) {
		calls := 0
		_, err := collectLedgerExportPages(t.Context(), 1000, func(_ context.Context, cursor string, _ int) (*api.FindingLedgerResponse, error) {
			calls++
			if calls > 5 {
				t.Fatal("loop did not terminate on repeated cursor")
			}
			return &api.FindingLedgerResponse{
				Entries:    makeSyntheticLedgerEntries(0, 2),
				TotalMatch: 10,
				NextCursor: "cursor-stuck",
			}, nil
		})
		if err == nil {
			t.Fatal("expected repeated cursor error, got nil")
		}
		if calls != 2 {
			t.Fatalf("fetch calls = %d, want 2 (first page + repeated cursor detection)", calls)
		}
	})

	t.Run("revisited earlier cursor", func(t *testing.T) {
		cursors := []string{"c1", "c2", "c1"}
		calls := 0
		_, err := collectLedgerExportPages(t.Context(), 1000, func(_ context.Context, _ string, _ int) (*api.FindingLedgerResponse, error) {
			idx := calls
			calls++
			if idx >= len(cursors) {
				t.Fatal("loop did not terminate on revisited cursor")
			}
			return &api.FindingLedgerResponse{
				Entries:    makeSyntheticLedgerEntries(idx*2, 2),
				TotalMatch: 10,
				NextCursor: cursors[idx],
			}, nil
		})
		if err == nil {
			t.Fatal("expected revisited cursor error, got nil")
		}
		if calls != 3 {
			t.Fatalf("fetch calls = %d, want 3", calls)
		}
	})

	t.Run("empty page with non-empty next cursor", func(t *testing.T) {
		calls := 0
		_, err := collectLedgerExportPages(t.Context(), 1000, func(_ context.Context, _ string, _ int) (*api.FindingLedgerResponse, error) {
			calls++
			return &api.FindingLedgerResponse{
				Entries:    nil,
				TotalMatch: 5,
				NextCursor: fmt.Sprintf("c-%d", calls),
			}, nil
		})
		if err == nil {
			t.Fatal("expected non-advancing cursor error, got nil")
		}
		if calls != 1 {
			t.Fatalf("fetch calls = %d, want 1", calls)
		}
	})
}

func TestCollectLedgerExportPagesPreservesCancellation(t *testing.T) {
	t.Run("canceled before first page", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		calls := 0
		_, err := collectLedgerExportPages(ctx, 1000, func(_ context.Context, _ string, _ int) (*api.FindingLedgerResponse, error) {
			calls++
			return &api.FindingLedgerResponse{TotalMatch: 0}, nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if calls != 0 {
			t.Fatalf("fetch calls = %d, want 0", calls)
		}
	})

	t.Run("canceled mid-pagination", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		calls := 0
		_, err := collectLedgerExportPages(ctx, 1000, func(_ context.Context, _ string, _ int) (*api.FindingLedgerResponse, error) {
			calls++
			cancel()
			return &api.FindingLedgerResponse{
				Entries:    makeSyntheticLedgerEntries(0, 2),
				TotalMatch: 4,
				NextCursor: "page-2",
			}, nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if calls != 1 {
			t.Fatalf("fetch calls = %d, want 1", calls)
		}
	})
}

func TestCollectLedgerExportPagesEnforcesCeilingAndCountConsistency(t *testing.T) {
	t.Run("exceeds ceiling on first page total_match", func(t *testing.T) {
		calls := 0
		_, err := collectLedgerExportPages(t.Context(), 5000, func(_ context.Context, _ string, _ int) (*api.FindingLedgerResponse, error) {
			calls++
			return &api.FindingLedgerResponse{
				Entries:    makeSyntheticLedgerEntries(0, 500),
				TotalMatch: 5001,
				NextCursor: "page-2",
			}, nil
		})
		var limitErr *LedgerExportLimitError
		if !errors.As(err, &limitErr) {
			t.Fatalf("err = %v, want *LedgerExportLimitError", err)
		}
		if limitErr.TotalMatch != 5001 || limitErr.Limit != 5000 {
			t.Fatalf("limitErr = %+v, want TotalMatch=5001 Limit=5000", limitErr)
		}
		if calls != 1 {
			t.Fatalf("fetch calls = %d, want 1 (fail before fetching further pages)", calls)
		}
	})

	t.Run("fails closed when collected count disagrees with total_match", func(t *testing.T) {
		_, err := collectLedgerExportPages(t.Context(), 1000, func(_ context.Context, _ string, _ int) (*api.FindingLedgerResponse, error) {
			return &api.FindingLedgerResponse{
				Entries:    makeSyntheticLedgerEntries(0, 3),
				TotalMatch: 5,
				NextCursor: "",
			}, nil
		})
		if err == nil {
			t.Fatal("expected count mismatch error, got nil")
		}
	})

	t.Run("fails closed when total_match changes between pages", func(t *testing.T) {
		calls := 0
		_, err := collectLedgerExportPages(t.Context(), 1000, func(_ context.Context, _ string, _ int) (*api.FindingLedgerResponse, error) {
			calls++
			if calls == 1 {
				return &api.FindingLedgerResponse{
					Entries:    makeSyntheticLedgerEntries(0, 2),
					TotalMatch: 4,
					NextCursor: "page-2",
				}, nil
			}
			return &api.FindingLedgerResponse{
				Entries:    makeSyntheticLedgerEntries(2, 2),
				TotalMatch: 5,
				NextCursor: "",
			}, nil
		})
		if err == nil {
			t.Fatal("expected snapshot drift error, got nil")
		}
	})
}

func TestFindingLedgerExportUsesSingleFixedTimeAcrossMidnightUTC(t *testing.T) {
	store := NewSQLStore(testdbfixture.Open(t, "ledger-export-midnight.db"))
	root := "/tmp/midnight-export"
	now := time.Date(2026, 9, 9, 23, 59, 59, 0, time.UTC)
	afterMidnight := time.Date(2026, 9, 10, 0, 0, 1, 0, time.UTC)

	testutil.FailErr(t, "upsert series", store.Series.UpsertSeries(t.Context(), SeriesRow{
		CanonicalPath:                   root,
		ScannerID:                       "sast-a",
		Categories:                      []api.ScanCategory{api.ScanCategorySAST},
		LastCompletedAt:                 now,
		LastCoveredExecutionFingerprint: "exec-1",
		UpdatedAt:                       now,
	}))

	// Seed 4 open findings; fp-001 and fp-002 have an ignore expiring on 2026-09-10.
	// Sorted by state ASC (open rank=1, ignored rank=4) with pageSize=2:
	// - At 2026-09-09: page 1 = [fp-003 (open), fp-004 (open)], page 2 = [fp-001 (ignored), fp-002 (ignored)]
	// - If page 2 recomputed date('now') after midnight (2026-09-10), fp-001 and fp-002 flip to open,
	//   so OFFSET 2 returns [fp-003, fp-004] again (repeating fp-003/fp-004 and missing fp-001/fp-002!).
	for _, spec := range []struct {
		fp      string
		expires string
	}{
		{"fp-001", "2026-09-10"},
		{"fp-002", "2026-09-10"},
		{"fp-003", ""},
		{"fp-004", ""},
	} {
		finding := api.SecurityFinding{
			RuleID:       "rule-" + spec.fp,
			Level:        api.FindingLevelHigh,
			Message:      "msg-" + spec.fp,
			Fingerprints: api.SecurityFindingFingerprints{Primary: spec.fp},
			Locations:    []api.SecurityFindingLocation{{URI: "main.go", StartLine: 1}},
		}
		raw, err := json.Marshal(finding)
		testutil.FailErr(t, "marshal finding", err)
		ignoreID := ""
		ignoreReason := ""
		if spec.expires != "" {
			ignoreID = "ign-" + spec.fp
			ignoreReason = "temporary ignore"
		}
		_, err = store.DB().ExecContext(t.Context(), `
			INSERT INTO scan_finding_ledger (
				canonical_path, scanner_id, fingerprint, level, level_rank, kind, rule_id, message,
				uri, start_line, advisory_ids, hint_code, first_seen_at, first_scan_id, first_snapshot_id,
				last_event_at, last_scan_id, observations, state, left_coverage, left_execution, left_target_kind,
				finding_json, ignore_entry_id, ignore_reason, ignore_matched_on, ignore_justification, ignore_expires
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			root, "sast-a", spec.fp, "high", 1, "sast", finding.RuleID, finding.Message,
			"main.go", 1, "", "", now.Format(time.RFC3339Nano), "scan-1", "snap-1",
			now.Format(time.RFC3339Nano), "scan-1", 1, "open", "", "", "",
			string(raw), ignoreID, ignoreReason, "", "", spec.expires,
		)
		testutil.FailErr(t, "insert ledger row "+spec.fp, err)
	}

	req := api.FindingLedgerQueryRequest{Sort: api.FindingLedgerSortState, Order: "desc"}
	// Control: demonstrate, with a cursor that carries no day, that changing the date between page 1 and page 2 repeats fp-003/fp-004 and misses fp-001/fp-002.
	filter1, err := newLedgerFilter(root, req)
	testutil.FailErr(t, "filter1", err)
	filter1.AsOfDate = now.Format(time.DateOnly)
	filter2 := filter1
	filter2.AsOfDate = afterMidnight.Format(time.DateOnly)
	order, err := ledgerSortOrder(req.Sort, req.Order)
	testutil.FailErr(t, "order", err)
	scope := pagecursor.Scope(root, filter1.FilterJson, string(order.key), "0")
	p1, err := findingLedgerPageWithQueries(t.Context(), db.New(store.DB()), filter1, order, scope, "", 2, now)
	testutil.FailErr(t, "page 1 before midnight", err)
	unpinned, err := findingLedgerPages.Encode(scope, ledgerCursor{Offset: 2})
	testutil.FailErr(t, "cursor without a day", err)
	p2Drifted, err := findingLedgerPageWithQueries(t.Context(), db.New(store.DB()), filter2, order, scope, unpinned, 2, afterMidnight)
	testutil.FailErr(t, "page 2 after midnight", err)
	if p1.Entries[0].Finding.Fingerprints.Primary != "fp-003" || p2Drifted.Entries[0].Finding.Fingerprints.Primary != "fp-003" {
		t.Fatalf("expected midnight date drift control to repeat fp-003 across pages; p1=%v p2=%v",
			p1.Entries[0].Finding.Fingerprints.Primary, p2Drifted.Entries[0].Finding.Fingerprints.Primary)
	}

	// Fixed-time export across multiple pages returns every finding once with consistent pre-midnight state.
	entries, err := store.Ignores.findingLedgerExportAt(t.Context(), root, req, 100, 2, now)
	testutil.FailErr(t, "fixed-time export", err)
	if len(entries) != 4 {
		t.Fatalf("exported %d entries, want 4", len(entries))
	}
	seen := map[string]api.FindingLedgerState{}
	for _, e := range entries {
		fp := e.Finding.Fingerprints.Primary
		if _, dup := seen[fp]; dup {
			t.Fatalf("duplicate finding %s in fixed-time export", fp)
		}
		seen[fp] = e.State
		if (fp == "fp-001" || fp == "fp-002") && (e.State != api.FindingLedgerIgnored || e.Ignore == nil || e.Ignore.Expired) {
			t.Fatalf("%s = state %q ignore=%+v, want active ignored at %s", fp, e.State, e.Ignore, now.Format(time.DateOnly))
		}
	}
	if len(seen) != 4 {
		t.Fatalf("unique exported findings = %+v, want all 4", seen)
	}
}

func TestFindingLedgerStateRuleParityAcrossViewAndQueries(t *testing.T) {
	store := NewSQLStore(testdbfixture.Open(t, "ledger-state-parity.db"))
	root := "/tmp/state-parity"
	// Use SQLite's current UTC date so scan_finding_ledger_view's date('now') and
	// explicit AsOfDate in ListFindingLedger / CountFindingLedger evaluate the exact same day.
	var todayStr string
	testutil.FailErr(t, "read sqlite utc date", store.DB().QueryRowContext(t.Context(), "SELECT date('now')").Scan(&todayStr))
	today, err := time.Parse(time.DateOnly, todayStr)
	testutil.FailErr(t, "parse sqlite utc date", err)
	yesterdayStr := today.AddDate(0, 0, -1).Format(time.DateOnly)
	tomorrowStr := today.AddDate(0, 0, 1).Format(time.DateOnly)
	now := today.Add(12 * time.Hour)

	testutil.FailErr(t, "upsert series", store.Series.UpsertSeries(t.Context(), SeriesRow{
		CanonicalPath:                   root,
		ScannerID:                       "sast-a",
		Categories:                      []api.ScanCategory{api.ScanCategorySAST},
		LastCompletedAt:                 now,
		LastCoveredExecutionFingerprint: "exec-current",
		UpdatedAt:                       now,
	}))

	type rowSpec struct {
		fp             string
		rawState       string
		ignoreID       string
		ignoreExpires  string
		leftCoverage   string
		leftExecution  string
		leftTargetKind string
		wantState      api.FindingLedgerState
	}
	specs := []rowSpec{
		{fp: "fp-01-open", rawState: "open", wantState: api.FindingLedgerOpen},
		{fp: "fp-02-reopened", rawState: "reopened", wantState: api.FindingLedgerReopened},
		{fp: "fp-03-ignore-tomorrow", rawState: "open", ignoreID: "i1", ignoreExpires: tomorrowStr, wantState: api.FindingLedgerIgnored},
		{fp: "fp-04-ignore-today", rawState: "open", ignoreID: "i2", ignoreExpires: todayStr, wantState: api.FindingLedgerOpen},
		{fp: "fp-05-ignore-yesterday", rawState: "open", ignoreID: "i3", ignoreExpires: yesterdayStr, wantState: api.FindingLedgerOpen},
		{fp: "fp-06-ignore-no-end", rawState: "open", ignoreID: "i4", ignoreExpires: "", wantState: api.FindingLedgerIgnored},
		{fp: "fp-07-reopened-ignore-no-end", rawState: "reopened", ignoreID: "i5", ignoreExpires: "", wantState: api.FindingLedgerIgnored},
		{fp: "fp-08-reopened-ignore-today", rawState: "reopened", ignoreID: "i6", ignoreExpires: todayStr, wantState: api.FindingLedgerReopened},
		{fp: "fp-09-exec-moved", rawState: "fixed", leftCoverage: "complete", leftExecution: "exec-stale", wantState: api.FindingLedgerUnverified},
		{fp: "fp-10-paths-bounded", rawState: "fixed", leftCoverage: "bounded", leftTargetKind: "paths", wantState: api.FindingLedgerFixed},
		{fp: "fp-11-complete", rawState: "fixed", leftCoverage: "complete", wantState: api.FindingLedgerFixed},
		{fp: "fp-12-full-bounded", rawState: "fixed", leftCoverage: "bounded", leftTargetKind: "full", wantState: api.FindingLedgerNotObserved},
		{fp: "fp-13-partial", rawState: "fixed", leftCoverage: "partial", wantState: api.FindingLedgerNotObserved},
		{fp: "fp-14-unavailable", rawState: "fixed", leftCoverage: "unavailable", wantState: api.FindingLedgerUnverified},
		{fp: "fp-15-empty-cov", rawState: "fixed", leftCoverage: "", wantState: api.FindingLedgerUnverified},
	}

	wantByFP := make(map[string]api.FindingLedgerState, len(specs))
	wantCountByState := make(map[api.FindingLedgerState]int64)
	for _, spec := range specs {
		wantByFP[spec.fp] = spec.wantState
		wantCountByState[spec.wantState]++
		finding := api.SecurityFinding{
			RuleID:       "rule-" + spec.fp,
			Level:        api.FindingLevelHigh,
			Message:      "msg-" + spec.fp,
			Fingerprints: api.SecurityFindingFingerprints{Primary: spec.fp},
			Locations:    []api.SecurityFindingLocation{{URI: "main.go", StartLine: 1}},
		}
		raw, err := json.Marshal(finding)
		testutil.FailErr(t, "marshal finding "+spec.fp, err)
		_, err = store.DB().ExecContext(t.Context(), `
			INSERT INTO scan_finding_ledger (
				canonical_path, scanner_id, fingerprint, level, level_rank, kind, rule_id, message,
				uri, start_line, advisory_ids, hint_code, first_seen_at, first_scan_id, first_snapshot_id,
				last_event_at, last_scan_id, observations, state, left_coverage, left_execution, left_target_kind,
				finding_json, ignore_entry_id, ignore_reason, ignore_matched_on, ignore_justification, ignore_expires
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			root, "sast-a", spec.fp, "high", 1, "sast", finding.RuleID, finding.Message,
			"main.go", 1, "", "", now.Format(time.RFC3339Nano), "scan-1", "snap-1",
			now.Format(time.RFC3339Nano), "scan-1", 1, spec.rawState, spec.leftCoverage, spec.leftExecution, spec.leftTargetKind,
			string(raw), spec.ignoreID, "reason", "", "", spec.ignoreExpires,
		)
		testutil.FailErr(t, "insert "+spec.fp, err)
	}

	// 1. View: scan_finding_ledger_view
	viewRows, err := store.DB().QueryContext(t.Context(),
		"SELECT fingerprint, CAST(ledger_state AS TEXT) FROM scan_finding_ledger_view WHERE canonical_path = ?", root)
	testutil.FailErr(t, "query view", err)
	defer func() { _ = viewRows.Close() }()
	viewStates := make(map[string]api.FindingLedgerState, len(specs))
	for viewRows.Next() {
		var fp, state string
		testutil.FailErr(t, "scan view row", viewRows.Scan(&fp, &state))
		viewStates[fp] = api.FindingLedgerState(state)
	}
	testutil.FailErr(t, "iterate view rows", viewRows.Err())

	// 2. ListFindingLedger query with explicit AsOfDate = todayStr
	q := db.New(store.DB())
	filterAll, err := newLedgerFilter(root, api.FindingLedgerQueryRequest{})
	testutil.FailErr(t, "new filter all", err)
	listRows, err := q.ListFindingLedger(t.Context(), db.ListFindingLedgerParams{
		CanonicalPath: root, FilterJson: filterAll.FilterJson, AsOfDate: todayStr,
		SortKey: "severity", SortDescending: 0, PageLimit: 100, PageOffset: 0,
	})
	testutil.FailErr(t, "ListFindingLedger", err)
	listStates := make(map[string]api.FindingLedgerState, len(listRows))
	for _, row := range listRows {
		listStates[row.Fingerprint] = api.FindingLedgerState(row.State)
	}

	for _, spec := range specs {
		if viewStates[spec.fp] != spec.wantState {
			t.Fatalf("view state for %s = %q, want %q", spec.fp, viewStates[spec.fp], spec.wantState)
		}
		if listStates[spec.fp] != spec.wantState {
			t.Fatalf("ListFindingLedger state for %s = %q, want %q", spec.fp, listStates[spec.fp], spec.wantState)
		}
	}

	// 3. CountFindingLedger query with explicit AsOfDate = todayStr per state
	for _, state := range []api.FindingLedgerState{
		api.FindingLedgerOpen,
		api.FindingLedgerReopened,
		api.FindingLedgerIgnored,
		api.FindingLedgerFixed,
		api.FindingLedgerNotObserved,
		api.FindingLedgerUnverified,
	} {
		filterState, err := newLedgerFilter(root, api.FindingLedgerQueryRequest{States: []api.FindingLedgerState{state}})
		testutil.FailErr(t, "filter state "+string(state), err)
		filterState.AsOfDate = todayStr
		gotCount, err := q.CountFindingLedger(t.Context(), filterState)
		testutil.FailErr(t, "CountFindingLedger "+string(state), err)
		if gotCount != wantCountByState[state] {
			t.Fatalf("CountFindingLedger(%s) = %d, want %d", state, gotCount, wantCountByState[state])
		}
	}
}
