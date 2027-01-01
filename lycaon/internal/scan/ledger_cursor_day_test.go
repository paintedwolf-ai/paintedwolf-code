package scan

import (
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/pagecursor"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestFindingLedgerCursorPreservesAsOfDateAcrossMidnight(t *testing.T) {
	store := authorityTestStore(t)
	root := t.TempDir()
	ctx := t.Context()

	scanRec := authorityScan("ledger-day-1", "assess-1", root, "snap-1", "sast", api.ScanTargetFull, nil)
	testutil.FailErr(t, "insert scan", store.Runs.Insert(ctx, scanRec, nil, ""))
	f1 := findingstest.Finding("rule-1", api.FindingLevelHigh, "one", "a.go", 1)
	f2 := findingstest.Finding("rule-2", api.FindingLevelHigh, "two", "b.go", 2)
	done := completeNextScan(t, store, f1, f2)
	day1 := time.Date(2026, 9, 9, 23, 59, 0, 0, time.UTC)
	day2 := time.Date(2026, 9, 10, 0, 1, 0, 0, time.UTC)
	testutil.FailErr(t, "record events", store.Findings.RecordFindingHistory(ctx, &done, FindingHistory{Introduced: []api.SecurityFinding{f1, f2}}, day1))
	testutil.FailErr(t, "upsert series", store.Series.UpsertSeries(ctx, SeriesRow{
		CanonicalPath:                   root,
		ScannerID:                       "sast",
		Categories:                      []api.ScanCategory{api.ScanCategorySAST},
		LastCompletedAt:                 day1,
		LastCoveredExecutionFingerprint: "exec-1",
		UpdatedAt:                       day1,
	}))

	filter, err := newLedgerFilter(root, api.FindingLedgerQueryRequest{})
	testutil.FailErr(t, "newLedgerFilter", err)
	order, err := ledgerSortOrder("", "")
	testutil.FailErr(t, "ledgerSortOrder", err)
	scope := pagecursor.Scope(root, filter.FilterJson, string(order.key), "0")

	filterDay1 := filter
	filterDay1.AsOfDate = day1.Format(time.DateOnly)
	page1, err := findingLedgerPageWithQueries(ctx, store.tx.queries, filterDay1, order, scope, "", 1, day1)
	testutil.FailErr(t, "page 1", err)
	if len(page1.Entries) != 1 || page1.NextCursor == "" {
		t.Fatalf("page1 = %+v, want 1 entry and NextCursor", page1)
	}

	dec, err := findingLedgerPages.Decode(page1.NextCursor, scope)
	testutil.FailErr(t, "decode page1 cursor", err)
	if dec.AsOfDate != "2026-09-09" || dec.Offset != 1 {
		t.Fatalf("decoded cursor = %+v, want Offset=1 AsOfDate=2026-09-09", dec)
	}

	// Page 2 arrives on the next UTC day; cursor must keep day1 as the active day.
	filterDay2 := filter
	filterDay2.AsOfDate = day2.Format(time.DateOnly)
	page2, err := findingLedgerPageWithQueries(ctx, store.tx.queries, filterDay2, order, scope, page1.NextCursor, 1, day2)
	testutil.FailErr(t, "page 2", err)
	if len(page2.Entries) != 1 || page2.Entries[0].Finding.RuleID == page1.Entries[0].Finding.RuleID {
		t.Fatalf("page2 = %+v, want second distinct entry", page2)
	}
}
