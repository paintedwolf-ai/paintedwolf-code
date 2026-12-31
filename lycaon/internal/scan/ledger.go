package scan

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/pagecursor"
	scanignore "github.com/lycaon/lycaon/internal/scan/ignores"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	ledgerDefaultLimit = 50
	MaxLedgerPageSize  = 500
)

// LedgerExportLimitError reports that a ledger export query matched more
// findings than the configured export ceiling.
type LedgerExportLimitError struct {
	TotalMatch int
	Limit      int
}

func (e *LedgerExportLimitError) Error() string {
	return fmt.Sprintf("export matches %d findings, which exceeds the limit of %d; narrow the filters and try again", e.TotalMatch, e.Limit)
}

type ledgerCursor struct {
	Offset   int    `json:"o"`
	AsOfDate string `json:"d,omitempty"`
}

var findingLedgerPages = pagecursor.For[ledgerCursor]("finding_ledger")

func (s *IgnoreStore) FindingLedger(ctx context.Context, canonicalPath string, req api.FindingLedgerQueryRequest) (*api.FindingLedgerResponse, error) {
	if s == nil {
		return nil, fmt.Errorf("scan store not configured")
	}
	filter, err := newLedgerFilter(canonicalPath, req)
	if err != nil {
		return nil, err
	}
	order, err := ledgerSortOrder(req.Sort, req.Order)
	if err != nil {
		return nil, err
	}
	descending := "0"
	if order.descending {
		descending = "1"
	}
	asOf := time.Now().UTC()
	filter.AsOfDate = asOf.Format(time.DateOnly)
	scope := pagecursor.Scope(canonicalPath, filter.FilterJson, string(order.key), descending)
	out, err := findingLedgerPageWithQueries(ctx, s.tx.queries, filter, order, scope, req.Cursor, req.Limit, asOf)
	if err != nil {
		return nil, err
	}
	counts, byLevel, err := s.ledgerTotals(ctx, canonicalPath)
	if err != nil {
		return nil, err
	}
	out.Counts = counts
	out.ByLevel = byLevel
	return out, nil
}

// FindingLedgerExport reads every matching ledger entry up to maxEntries from
// one consistent read-only snapshot, failing closed if total matches exceed
// maxEntries or if pagination cannot complete without duplicates or omissions.
func (s *IgnoreStore) FindingLedgerExport(
	ctx context.Context,
	canonicalPath string,
	req api.FindingLedgerQueryRequest,
	maxEntries int,
) ([]api.FindingLedgerEntry, error) {
	return s.findingLedgerExportAt(ctx, canonicalPath, req, maxEntries, MaxLedgerPageSize, time.Now().UTC())
}

func (s *IgnoreStore) findingLedgerExportAt(
	ctx context.Context,
	canonicalPath string,
	req api.FindingLedgerQueryRequest,
	maxEntries int,
	pageSize int,
	asOf time.Time,
) ([]api.FindingLedgerEntry, error) {
	if s == nil {
		return nil, fmt.Errorf("scan store not configured")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if maxEntries <= 0 {
		return nil, fmt.Errorf("invalid finding ledger export limit %d", maxEntries)
	}
	if pageSize <= 0 || pageSize > MaxLedgerPageSize {
		pageSize = MaxLedgerPageSize
	}
	asOf = asOf.UTC()
	filter, err := newLedgerFilter(canonicalPath, req)
	if err != nil {
		return nil, err
	}
	filter.AsOfDate = asOf.Format(time.DateOnly)
	order, err := ledgerSortOrder(req.Sort, req.Order)
	if err != nil {
		return nil, err
	}
	descending := "0"
	if order.descending {
		descending = "1"
	}
	scope := pagecursor.Scope(canonicalPath, filter.FilterJson, string(order.key), descending)

	tx, err := s.tx.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin finding ledger export snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	qtx := s.tx.queries.WithTx(tx)

	return collectLedgerExportPages(ctx, maxEntries, func(ctx context.Context, cursor string, _ int) (*api.FindingLedgerResponse, error) {
		return findingLedgerPageWithQueries(ctx, qtx, filter, order, scope, cursor, pageSize, asOf)
	})
}

func collectLedgerExportPages(
	ctx context.Context,
	maxEntries int,
	fetch func(ctx context.Context, cursor string, pageSize int) (*api.FindingLedgerResponse, error),
) ([]api.FindingLedgerEntry, error) {
	if maxEntries <= 0 {
		return nil, fmt.Errorf("invalid finding ledger export limit %d", maxEntries)
	}
	seenCursors := make(map[string]struct{})
	cursor := ""
	expectedTotal := -1
	var entries []api.FindingLedgerEntry

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		page, err := fetch(ctx, cursor, MaxLedgerPageSize)
		if err != nil {
			return nil, err
		}
		if page == nil {
			return nil, fmt.Errorf("finding ledger export received nil page")
		}
		if expectedTotal < 0 {
			expectedTotal = page.TotalMatch
			if expectedTotal > maxEntries {
				return nil, &LedgerExportLimitError{TotalMatch: expectedTotal, Limit: maxEntries}
			}
			entries = make([]api.FindingLedgerEntry, 0, expectedTotal)
		} else if page.TotalMatch != expectedTotal {
			return nil, fmt.Errorf("finding ledger export snapshot changed mid-read: total_match %d != %d", page.TotalMatch, expectedTotal)
		}
		if len(entries)+len(page.Entries) > maxEntries {
			return nil, &LedgerExportLimitError{
				TotalMatch: max(expectedTotal, len(entries)+len(page.Entries)),
				Limit:      maxEntries,
			}
		}
		entries = append(entries, page.Entries...)
		if page.NextCursor == "" {
			break
		}
		if len(page.Entries) == 0 {
			return nil, fmt.Errorf("finding ledger export cursor did not advance")
		}
		if page.NextCursor == cursor {
			return nil, fmt.Errorf("finding ledger export encountered repeated cursor")
		}
		if _, repeated := seenCursors[page.NextCursor]; repeated {
			return nil, fmt.Errorf("finding ledger export encountered repeated cursor")
		}
		seenCursors[page.NextCursor] = struct{}{}
		cursor = page.NextCursor
	}

	if len(entries) != expectedTotal {
		return nil, fmt.Errorf("finding ledger export collected %d entries, expected %d", len(entries), expectedTotal)
	}
	return entries, nil
}

func findingLedgerPageWithQueries(
	ctx context.Context,
	queries *db.Queries,
	filter db.CountFindingLedgerParams,
	order ledgerOrder,
	scope string,
	cursor string,
	limit int,
	asOf time.Time,
) (*api.FindingLedgerResponse, error) {
	offset := 0
	if cursor != "" {
		dec, err := findingLedgerPages.Decode(cursor, scope)
		if err != nil {
			return nil, err
		}
		offset = dec.Offset
		if dec.AsOfDate != "" {
			if parsedDay, err := time.Parse(time.DateOnly, dec.AsOfDate); err == nil {
				filter.AsOfDate = dec.AsOfDate
				asOf = parsedDay
			}
		}
	}
	offset = max(offset, 0)
	if limit <= 0 {
		limit = ledgerDefaultLimit
	}
	limit = min(limit, MaxLedgerPageSize)

	total64, err := queries.CountFindingLedger(ctx, filter)
	if err != nil {
		return nil, fmt.Errorf("count finding ledger: %w", err)
	}
	total := int(total64)
	entries, err := ledgerPageWithQueries(ctx, queries, filter, order, limit, offset, asOf)
	if err != nil {
		return nil, err
	}
	out := &api.FindingLedgerResponse{
		Entries:    entries,
		TotalMatch: total,
	}
	if offset+len(entries) < total {
		nextCursor, err := findingLedgerPages.Encode(scope, ledgerCursor{
			Offset:   offset + len(entries),
			AsOfDate: filter.AsOfDate,
		})
		if err != nil {
			return nil, err
		}
		out.NextCursor = nextCursor
	}
	return out, nil
}

func ledgerPageWithQueries(ctx context.Context, queries *db.Queries, filter db.CountFindingLedgerParams, order ledgerOrder, limit, offset int, asOf time.Time) ([]api.FindingLedgerEntry, error) {
	descending := int64(0)
	if order.descending {
		descending = 1
	}
	rows, err := queries.ListFindingLedger(ctx, db.ListFindingLedgerParams{
		CanonicalPath: filter.CanonicalPath, FilterJson: filter.FilterJson,
		AsOfDate: filter.AsOfDate,
		SortKey:  string(order.key), SortDescending: descending,
		PageLimit: int64(limit), PageOffset: int64(offset),
	})
	if err != nil {
		return nil, fmt.Errorf("read finding ledger: %w", err)
	}
	out := make([]api.FindingLedgerEntry, 0, len(rows))
	for _, row := range rows {
		entry, err := ledgerEntryFrom(row, asOf)
		if err != nil {
			return nil, err
		}
		out = append(out, entry)
	}
	return out, nil
}

func ledgerEntryFrom(row db.ListFindingLedgerRow, asOf time.Time) (api.FindingLedgerEntry, error) {
	var finding api.SecurityFinding
	if err := json.Unmarshal([]byte(row.FindingJson), &finding); err != nil {
		return api.FindingLedgerEntry{}, fmt.Errorf("decode ledger finding %s: %w", row.Fingerprint, err)
	}
	firstSeen, err := db.ParseTime(row.FirstSeenAt)
	if err != nil {
		return api.FindingLedgerEntry{}, fmt.Errorf("parse first_seen_at for %s: %w", row.Fingerprint, err)
	}
	finding.History = &api.SecurityFindingHistory{
		IntroducedAt:         firstSeen,
		IntroducedSnapshotID: row.FirstSnapshotID,
		IntroducedScanID:     row.FirstScanID,
	}
	entry := api.FindingLedgerEntry{
		Finding:      finding,
		State:        api.FindingLedgerState(row.State),
		ScannerID:    row.ScannerID,
		FirstSeenAt:  firstSeen,
		Observations: int(row.Observations),
		LastScanID:   row.LastScanID,
	}
	lastEvent, err := db.ParseTime(row.LastEventAt)
	if err != nil {
		return api.FindingLedgerEntry{}, fmt.Errorf("parse last_event_at for %s: %w", row.Fingerprint, err)
	}
	entry.LastSeenAt = ledgerLastSeen(entry.State, lastEvent, row.SeriesCompletedAt)
	if !entry.State.IsPresent() {
		entry.Absence = &api.FindingAbsence{
			ObservedAt:     lastEvent,
			ScanID:         row.LastScanID,
			CoverageStatus: api.ScanCoverageStatus(row.LeftCoverage),
			ExecutionMoved: row.LeftExecution != "" && row.SeriesExecution != "" && row.LeftExecution != row.SeriesExecution,
		}
	}
	if ignore := ledgerIgnoreFrom(row, asOf); ignore != nil {
		entry.Ignore = ignore
	}
	return entry, nil
}

// ledgerLastSeen is the series' latest completion for a present finding, or
// the finding's final event once it left.
func ledgerLastSeen(state api.FindingLedgerState, lastEvent time.Time, seriesCompleted string) time.Time {
	if !state.IsPresent() {
		return lastEvent
	}
	completed, err := db.ParseTime(seriesCompleted)
	if err != nil || completed.Before(lastEvent) {
		return lastEvent
	}
	return completed
}

// Keep lapsed ignore decisions to explain reopened findings.
func ledgerIgnoreFrom(row db.ListFindingLedgerRow, asOf time.Time) *api.FindingIgnore {
	if strings.TrimSpace(row.IgnoreEntryID) == "" {
		return nil
	}
	ignore := &api.FindingIgnore{
		EntryID:       row.IgnoreEntryID,
		Reason:        row.IgnoreReason,
		MatchedOn:     row.IgnoreMatchedOn,
		Justification: api.FindingIgnoreJustification(row.IgnoreJustification),
		ExpiresOn:     strings.TrimSpace(row.IgnoreExpires),
	}
	ignore.Expired = scanignore.IgnoreEntry{Expires: ignore.ExpiresOn}.Expired(asOf)
	return ignore
}

// ledgerTotals counts the whole ledger, regardless of the query's filters.
func (s *IgnoreStore) ledgerTotals(ctx context.Context, canonicalPath string) (api.FindingLedgerCounts, map[string]int, error) {
	counts := api.FindingLedgerCounts{}
	byLevel := make(map[string]int, len(api.AllFindingLevelValues()))
	for _, level := range api.AllFindingLevelValues() {
		byLevel[string(level)] = 0
	}

	rows, err := s.tx.queries.CountFindingLedgerTotals(ctx, canonicalPath)
	if err != nil {
		return counts, nil, fmt.Errorf("count finding ledger totals: %w", err)
	}
	for _, row := range rows {
		state, level, total := row.State, row.Level, int(row.Total)
		switch api.FindingLedgerState(state) {
		case api.FindingLedgerOpen:
			counts.Open += total
		case api.FindingLedgerReopened:
			counts.Reopened += total
		case api.FindingLedgerFixed:
			counts.Fixed += total
		case api.FindingLedgerNotObserved:
			counts.NotObserved += total
		case api.FindingLedgerUnverified:
			counts.Unverified += total
		case api.FindingLedgerIgnored:
			counts.Ignored += total
		}
		if _, known := byLevel[level]; known {
			byLevel[level] += total
		} else {
			byLevel[string(api.FindingLevelUnknown)] += total
		}
	}
	return counts, byLevel, nil
}

type ledgerOrder struct {
	key        api.FindingLedgerSort
	descending bool
}

func ledgerSortOrder(key api.FindingLedgerSort, order string) (ledgerOrder, error) {
	switch key {
	case api.FindingLedgerSortSeverity, api.FindingLedgerSortFinding,
		api.FindingLedgerSortLocation, api.FindingLedgerSortState,
		api.FindingLedgerSortFirstSeen, api.FindingLedgerSortLastSeen:
	case "":
		key = api.FindingLedgerSortSeverity
	default:
		return ledgerOrder{}, fmt.Errorf("unknown finding ledger sort %q", key)
	}
	order = strings.TrimSpace(order)
	if order == "" {
		order = "desc"
		if key == api.FindingLedgerSortFinding || key == api.FindingLedgerSortLocation {
			order = "asc"
		}
	}
	descending := strings.EqualFold(order, "desc")
	// Severity and state use lower ranks for more urgent findings.
	if key == api.FindingLedgerSortSeverity || key == api.FindingLedgerSortState {
		descending = !descending
	}
	return ledgerOrder{key: key, descending: descending}, nil
}
