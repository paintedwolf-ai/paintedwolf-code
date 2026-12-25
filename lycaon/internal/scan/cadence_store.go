package scan

import (
	"context"
	"encoding/json"
	"fmt"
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

func seriesFromRow(row db.ScanSeries) (SeriesRow, error) {
	series := SeriesRow{
		CanonicalPath: row.CanonicalPath, ScannerID: row.ScannerID,
		DesiredPassID: row.DesiredPassID, DesiredTrigger: api.ScanTrigger(row.DesiredTrigger),
		DispatchToken: row.DispatchToken, DispatchPassID: row.DispatchPassID,
		DispatchTrigger: api.ScanTrigger(row.DispatchTrigger), ActiveScanID: row.ActiveScanID,
		LastFileCount:                   int(row.LastFileCount),
		LastSuccessfulScanID:            row.LastSuccessfulScanID,
		LastCoveredSnapshotID:           row.LastCoveredSnapshotID,
		LastCoveredExecutionFingerprint: row.LastCoveredExecutionFingerprint,
	}
	for _, field := range []struct {
		part, raw string
		target    any
	}{
		{"categories", row.CategoriesJson, &series.Categories},
		{"changed files", row.DesiredPathsJson, &series.DesiredPaths},
		{"files of the claimed scan", row.DispatchPathsJson, &series.DispatchPaths},
	} {
		if field.raw == "" {
			continue
		}
		if err := json.Unmarshal([]byte(field.raw), field.target); err != nil {
			return SeriesRow{}, unreadableSeries(row, field.part, err)
		}
	}
	for _, field := range []struct {
		part, raw string
		target    *time.Time
	}{
		{"first change", row.DirtySinceAt, &series.DirtySinceAt},
		{"due time", row.DueAt, &series.DueAt},
		{"latest due time", row.MaxDueAt, &series.MaxDueAt},
		{"claim time", row.ClaimHeartbeatAt, &series.ClaimHeartbeatAt},
		{"last start", row.LastStartedAt, &series.LastStartedAt},
		{"last end", row.LastCompletedAt, &series.LastCompletedAt},
		{"last update", row.UpdatedAt, &series.UpdatedAt},
	} {
		at, err := db.ParseTime(field.raw)
		if err != nil {
			return SeriesRow{}, unreadableSeries(row, field.part, err)
		}
		*field.target = at
	}
	return series, nil
}

func unreadableSeries(row db.ScanSeries, part string, err error) error {
	return fmt.Errorf("schedule of %s for %s, %s: %w: %w", row.ScannerID, row.CanonicalPath, part, ErrUnreadable, err)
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
	out, err := seriesFromDB(s, row)
	if err != nil {
		return nil, err
	}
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
		series, err := seriesFromDB(s, row)
		if err != nil {
			return nil, err
		}
		out = append(out, series)
	}
	return out, nil
}

// DueRoots names the project folders with a scan to dispatch. It decodes no
// schedule, so a damaged one holds up only its own folder.
func (s *SeriesStore) DueRoots(ctx context.Context, now time.Time) ([]string, error) {
	rows, err := s.tx.queries.ListDueScanSeries(ctx, db.ListDueScanSeriesParams{
		NowAt: formatCadenceTime(now), RecoverBeforeAt: formatCadenceTime(now.Add(-DispatchClaimTTL)),
	})
	if err != nil {
		return nil, err
	}
	roots := make([]string, 0, len(rows))
	for _, row := range rows {
		roots = append(roots, row.CanonicalPath)
	}
	return UniqueSortedStrings(roots), nil
}

// ActiveScanIDs names the scans that a schedule waits for.
func (s *SeriesStore) ActiveScanIDs(ctx context.Context) ([]string, error) {
	rows, err := s.tx.queries.ListActiveScanSeries(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ActiveScanID)
	}
	return ids, nil
}

func (s *SeriesStore) SeriesByActiveScan(ctx context.Context, scanID string) (*SeriesRow, error) {
	row, err := s.tx.queries.GetScanSeriesByActiveScan(ctx, scanID)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out, err := seriesFromDB(s, row)
	if err != nil {
		return nil, err
	}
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

func (s *SeriesStore) UpsertSeries(ctx context.Context, row SeriesRow) error {
	categories, err := categoriesJSON(row.Categories)
	if err != nil {
		return err
	}
	err = s.tx.queries.UpsertScanSeries(ctx, db.UpsertScanSeriesParams{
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
	return finishUpsertSeries(s, row, err)
}

// DispatchClaimTTL bounds a persisted dispatch lease without a heartbeat.
const DispatchClaimTTL = 2 * time.Minute

func (s *SeriesStore) NextSeriesDue(ctx context.Context) (time.Time, error) {
	raw, err := s.tx.queries.NextScanSeriesDue(ctx)
	if err != nil {
		return time.Time{}, err
	}
	return db.ParseTime(raw)
}

func (s *SeriesStore) OldestDispatchHeartbeat(ctx context.Context) (time.Time, error) {
	raw, err := s.tx.queries.OldestScanDispatchHeartbeat(ctx)
	if err != nil {
		return time.Time{}, err
	}
	return db.ParseTime(raw)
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
