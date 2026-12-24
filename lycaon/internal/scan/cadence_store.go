package scan

import (
	"context"
	"encoding/json"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// SeriesRow retains pending changes alongside one active scanner generation.
type SeriesRow struct {
	CanonicalPath                   string
	ScannerID                       string
	Categories                      []api.ScanCategory
	DesiredPassID                   string
	DesiredPaths                    []string
	DesiredTrigger                  api.ScanTrigger
	DirtySinceAt                    time.Time
	DueAt                           time.Time
	MaxDueAt                        time.Time
	DispatchToken                   string
	ClaimHeartbeatAt                time.Time
	DispatchPassID                  string
	DispatchPaths                   []string
	DispatchTrigger                 api.ScanTrigger
	ActiveScanID                    string
	LastFileCount                   int
	LastStartedAt                   time.Time
	LastCompletedAt                 time.Time
	LastSuccessfulScanID            string
	LastCoveredSnapshotID           string
	LastCoveredExecutionFingerprint string
	ConsecutiveFailures             int
	UnavailableReason               scancatalog.ConfigFaultReason
	UnavailableDetail               string
	UnavailableContractIdentity     string
	UpdatedAt                       time.Time
}

func (row SeriesRow) WantsDispatch() bool {
	return row.DesiredPassID != "" || len(row.DesiredPaths) > 0 || row.DesiredTrigger != ""
}

// OwesPass reports whether the series still owes passID its member scan.
func (row SeriesRow) OwesPass(passID string) bool {
	return passID != "" && (row.DesiredPassID == passID || row.DispatchPassID == passID)
}

func seriesFromRow(row db.ScanSeries) SeriesRow {
	return SeriesRow{
		CanonicalPath: row.CanonicalPath, ScannerID: row.ScannerID,
		Categories:     parseSeriesCategories(row.CategoriesJson),
		DesiredPassID:  row.DesiredPassID,
		DesiredPaths:   parseSeriesPaths(row.DesiredPathsJson),
		DesiredTrigger: api.ScanTrigger(row.DesiredTrigger),
		DirtySinceAt:   parseCadenceTime(row.DirtySinceAt), DueAt: parseCadenceTime(row.DueAt),
		MaxDueAt: parseCadenceTime(row.MaxDueAt), DispatchToken: row.DispatchToken,
		ClaimHeartbeatAt: parseCadenceTime(row.ClaimHeartbeatAt),
		DispatchPassID:   row.DispatchPassID,
		DispatchPaths:    parseSeriesPaths(row.DispatchPathsJson),
		DispatchTrigger:  api.ScanTrigger(row.DispatchTrigger), ActiveScanID: row.ActiveScanID,
		LastFileCount: int(row.LastFileCount), LastStartedAt: parseCadenceTime(row.LastStartedAt),
		LastCompletedAt:                 parseCadenceTime(row.LastCompletedAt),
		LastSuccessfulScanID:            row.LastSuccessfulScanID,
		LastCoveredSnapshotID:           row.LastCoveredSnapshotID,
		LastCoveredExecutionFingerprint: row.LastCoveredExecutionFingerprint,
		UpdatedAt:                       parseCadenceTime(row.UpdatedAt),
	}
}

func parseSeriesCategories(raw string) []api.ScanCategory {
	var categories []api.ScanCategory
	_ = json.Unmarshal([]byte(raw), &categories)
	return categories
}

func parseSeriesPaths(raw string) []string {
	var paths []string
	_ = json.Unmarshal([]byte(raw), &paths)
	return paths
}

func parseCadenceTime(raw string) time.Time {
	t, err := db.ParseTime(raw)
	if err != nil {
		return time.Time{}
	}
	return t
}

func formatCadenceTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return timelayout.Format(t.UTC())
}

func seriesPathsJSON(paths []string) string {
	if len(paths) == 0 {
		return "[]"
	}
	b, err := literaljson.Marshal(paths)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func (s *SeriesStore) GetSeries(ctx context.Context, canonicalPath, scannerID string) (*SeriesRow, error) {
	row, err := s.tx.queries.GetScanSeries(ctx, db.GetScanSeriesParams{
		CanonicalPath: canonicalPath, ScannerID: scannerID,
	})
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := seriesFromDB(s, row)
	return &out, nil
}

func (s *SeriesStore) ListRoots(ctx context.Context) ([]string, error) {
	return s.tx.queries.ListScanSeriesRoots(ctx)
}

func (s *SeriesStore) ListSeriesForPath(ctx context.Context, canonicalPath string) ([]SeriesRow, error) {
	rows, err := s.tx.queries.ListScanSeriesForPath(ctx, canonicalPath)
	if err != nil {
		return nil, err
	}
	out := make([]SeriesRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, seriesFromDB(s, row))
	}
	return out, nil
}

func (s *SeriesStore) ListDueSeries(ctx context.Context, now time.Time) ([]SeriesRow, error) {
	rows, err := s.tx.queries.ListDueScanSeries(ctx, db.ListDueScanSeriesParams{
		NowAt: formatCadenceTime(now), RecoverBeforeAt: formatCadenceTime(now.Add(-DispatchClaimTTL)),
	})
	if err != nil {
		return nil, err
	}
	out := make([]SeriesRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, seriesFromDB(s, row))
	}
	return out, nil
}

func (s *SeriesStore) ListActiveSeries(ctx context.Context) ([]SeriesRow, error) {
	rows, err := s.tx.queries.ListActiveScanSeries(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]SeriesRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, seriesFromDB(s, row))
	}
	return out, nil
}

func (s *SeriesStore) SeriesByActiveScan(ctx context.Context, scanID string) (*SeriesRow, error) {
	row, err := s.tx.queries.GetScanSeriesByActiveScan(ctx, scanID)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := seriesFromDB(s, row)
	return &out, nil
}

// HeartbeatClaim extends the claim only while its token still matches.
func (s *SeriesStore) HeartbeatClaim(ctx context.Context, row SeriesRow, at time.Time) error {
	if row.DispatchToken == "" {
		return nil
	}
	_, err := s.tx.queries.HeartbeatScanSeriesClaim(ctx, db.HeartbeatScanSeriesClaimParams{
		HeartbeatAt: formatCadenceTime(at), CanonicalPath: row.CanonicalPath,
		ScannerID: row.ScannerID, DispatchToken: row.DispatchToken,
	})
	return err
}

func (s *SeriesStore) DeleteSeries(ctx context.Context, canonicalPath, scannerID string) error {
	err := s.tx.queries.DeleteScanSeries(ctx, db.DeleteScanSeriesParams{
		CanonicalPath: canonicalPath, ScannerID: scannerID,
	})
	return finishDeleteSeries(s, canonicalPath, scannerID, err)
}

// ChangeSeries changes the stored series in one transaction and returns it as
// stored, or nil when there is none. change reports whether it changed the row
// and must not use the database.
func (s *SeriesStore) ChangeSeries(ctx context.Context, canonicalPath, scannerID string, change func(*SeriesRow) bool) (*SeriesRow, error) {
	tx, err := s.tx.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	queries := s.tx.queries.WithTx(tx)
	stored, err := queries.GetScanSeries(ctx, db.GetScanSeriesParams{
		CanonicalPath: canonicalPath, ScannerID: scannerID,
	})
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	row := seriesFromDB(s, stored)
	if !change(&row) {
		return &row, nil
	}
	if err := writeSeries(ctx, queries, row); err != nil {
		return nil, err
	}
	return &row, finishUpsertSeries(s, row, tx.Commit())
}

// UpsertSeries stores a series the caller composed. ChangeSeries changes a stored one.
func (s *SeriesStore) UpsertSeries(ctx context.Context, row SeriesRow) error {
	return finishUpsertSeries(s, row, writeSeries(ctx, s.tx.queries, row))
}

func writeSeries(ctx context.Context, queries *db.Queries, row SeriesRow) error {
	categories, err := categoriesJSON(row.Categories)
	if err != nil {
		return err
	}
	return queries.UpsertScanSeries(ctx, db.UpsertScanSeriesParams{
		CanonicalPath: row.CanonicalPath, ScannerID: row.ScannerID, CategoriesJson: categories,
		DesiredPassID:    row.DesiredPassID,
		DesiredPathsJson: seriesPathsJSON(row.DesiredPaths), DesiredTrigger: string(row.DesiredTrigger),
		DirtySinceAt: formatCadenceTime(row.DirtySinceAt), DueAt: formatCadenceTime(row.DueAt),
		MaxDueAt: formatCadenceTime(row.MaxDueAt), DispatchToken: row.DispatchToken,
		ClaimHeartbeatAt: formatCadenceTime(row.ClaimHeartbeatAt),
		DispatchPassID:   row.DispatchPassID, DispatchPathsJson: seriesPathsJSON(row.DispatchPaths),
		DispatchTrigger: string(row.DispatchTrigger), ActiveScanID: row.ActiveScanID,
		LastFileCount: int64(row.LastFileCount), LastStartedAt: formatCadenceTime(row.LastStartedAt),
		LastCompletedAt: formatCadenceTime(row.LastCompletedAt), LastSuccessfulScanID: row.LastSuccessfulScanID,
		LastCoveredSnapshotID:           row.LastCoveredSnapshotID,
		LastCoveredExecutionFingerprint: row.LastCoveredExecutionFingerprint, UpdatedAt: formatCadenceTime(row.UpdatedAt),
	})
}

// DispatchClaimTTL bounds a persisted dispatch lease without a heartbeat.
const DispatchClaimTTL = 2 * time.Minute

func (s *SeriesStore) NextSeriesDue(ctx context.Context) (time.Time, error) {
	raw, err := s.tx.queries.NextScanSeriesDue(ctx)
	return parseCadenceTime(raw), err
}
func (s *SeriesStore) OldestDispatchHeartbeat(ctx context.Context) (time.Time, error) {
	raw, err := s.tx.queries.OldestScanDispatchHeartbeat(ctx)
	return parseCadenceTime(raw), err
}
func (s *FindingStore) FindingChangesSince(ctx context.Context, canonical string, since time.Time) (int, int, error) {
	counts, err := s.tx.queries.CountScanFindingEventsSince(ctx, db.CountScanFindingEventsSinceParams{CanonicalPath: canonical, ObservedAt: timelayout.Format(since)})
	if err != nil {
		return 0, 0, err
	}
	return int(asInt64(counts.Introduced)), int(asInt64(counts.Fixed)), nil
}

func asInt64(value any) int64 {
	switch v := value.(type) {
	case int64:
		return v
	case int:
		return int64(v)
	case float64:
		return int64(v)
	}
	return 0
}
