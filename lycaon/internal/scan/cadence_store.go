package scan

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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
	OwesFromOrder                   int64
	ConsecutiveFailures             int
	UnavailableReason               scancatalog.ConfigFaultReason
	UnavailableDetail               string
	UnavailableContractIdentity     string
	UpdatedAt                       time.Time
}

func (row SeriesRow) WantsDispatch() bool {
	return row.DesiredPassID != "" || len(row.DesiredPaths) > 0 || row.DesiredTrigger != ""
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
		OwesFromOrder:                   row.OwesFromOrder,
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
			return SeriesRow{}, damagedSeries(row, field.part, err)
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
			return SeriesRow{}, damagedSeries(row, field.part, err)
		}
		*field.target = at
	}
	return series, nil
}

func damagedSeries(row db.ScanSeries, part string, err error) error {
	return fmt.Errorf("schedule of %s for %s, %s: %w: %w", row.ScannerID, row.CanonicalPath, part, db.ErrDamaged, err)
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
	return listSeriesForPath(ctx, s.tx.queries, s, canonicalPath)
}

func listSeriesForPath(ctx context.Context, q *db.Queries, s *SeriesStore, canonicalPath string) ([]SeriesRow, error) {
	rows, err := q.ListScanSeriesForPath(ctx, canonicalPath)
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

// ScannerIDsForPath names the scanners stored for the project directory.
func (s *SeriesStore) ScannerIDsForPath(ctx context.Context, projectDir string) ([]string, error) {
	canonical, err := CanonicalPath(projectDir)
	if err != nil {
		return nil, err
	}
	rows, err := s.ListSeriesForPath(ctx, canonical)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ScannerID)
	}
	return ids, nil
}

// ScheduledRoot is a project folder with scans to dispatch.
type ScheduledRoot struct {
	CanonicalPath string
	Series        []SeriesRow
	// Damaged says which schedule of the folder cannot be read.
	Damaged error
}

// ScheduledRoots lists the folders with scans to dispatch in path order. A
// schedule that cannot be read holds up only its own folder.
func (s *SeriesStore) ScheduledRoots(ctx context.Context) ([]ScheduledRoot, error) {
	rows, err := s.tx.queries.ListScheduledScanSeries(ctx)
	if err != nil {
		return nil, err
	}
	var roots []ScheduledRoot
	for _, row := range rows {
		if len(roots) == 0 || roots[len(roots)-1].CanonicalPath != row.CanonicalPath {
			roots = append(roots, ScheduledRoot{CanonicalPath: row.CanonicalPath})
		}
		root := &roots[len(roots)-1]
		series, err := seriesFromDB(s, row)
		if err != nil {
			root.Damaged = errors.Join(root.Damaged, err)
			continue
		}
		root.Series = append(root.Series, series)
	}
	return roots, nil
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

// MarkSeriesUnavailable clears pass demand and dispatch claims, advances
// owes_from_order in one write, and records the in-memory config-fault state.
func (s *SeriesStore) MarkSeriesUnavailable(ctx context.Context, row SeriesRow) error {
	err := s.tx.queries.MarkScanSeriesUnavailable(ctx, db.MarkScanSeriesUnavailableParams{
		DesiredPathsJson: seriesPathsJSON(row.DesiredPaths),
		DesiredTrigger:   string(row.DesiredTrigger),
		UpdatedAt:        formatCadenceTime(row.UpdatedAt),
		CanonicalPath:    row.CanonicalPath,
		ScannerID:        row.ScannerID,
	})
	return finishUpsertSeries(s, row, err)
}

// ClearSeriesDemand clears pending demand and advances owes_from_order in one write.
func (s *SeriesStore) ClearSeriesDemand(ctx context.Context, row SeriesRow) error {
	err := s.tx.queries.ClearScanSeriesDemand(ctx, db.ClearScanSeriesDemandParams{
		UpdatedAt:     formatCadenceTime(row.UpdatedAt),
		CanonicalPath: row.CanonicalPath,
		ScannerID:     row.ScannerID,
	})
	return finishUpsertSeries(s, row, err)
}

// SyncSeries deletes deselected rows and upserts changed rows for canonicalPath
// in one transaction, updating in-memory runtime state only after commit.
func (s *SeriesStore) SyncSeries(ctx context.Context, canonicalPath string, deleteScannerIDs []string, upsert []SeriesRow) error {
	if len(deleteScannerIDs) == 0 && len(upsert) == 0 {
		return nil
	}
	return db.InTx(ctx, s.tx.db, s.tx.queries, func() {
		for _, scannerID := range deleteScannerIDs {
			_ = finishDeleteSeries(s, canonicalPath, scannerID, nil)
		}
		for _, row := range upsert {
			storeSeriesRuntimeState(s, row)
		}
		s.Changed.Notify()
	}, func(q *db.Queries, _ *sql.Tx) error {
		for _, scannerID := range deleteScannerIDs {
			if err := q.DeleteScanSeries(ctx, db.DeleteScanSeriesParams{
				CanonicalPath: canonicalPath, ScannerID: scannerID,
			}); err != nil {
				return err
			}
		}
		for _, row := range upsert {
			params, err := seriesParams(row)
			if err != nil {
				return err
			}
			if err := q.UpsertScanSeries(ctx, params); err != nil {
				return err
			}
		}
		return nil
	})
}

// UpsertSeries stores every row or none.
func (s *SeriesStore) UpsertSeries(ctx context.Context, rows ...SeriesRow) error {
	if len(rows) == 0 {
		return nil
	}
	return db.InTx(ctx, s.tx.db, s.tx.queries, func() {
		for _, row := range rows {
			storeSeriesRuntimeState(s, row)
		}
		s.Changed.Notify()
	}, func(q *db.Queries, _ *sql.Tx) error {
		for _, row := range rows {
			params, err := seriesParams(row)
			if err != nil {
				return err
			}
			if err := q.UpsertScanSeries(ctx, params); err != nil {
				return err
			}
		}
		return nil
	})
}

func seriesParams(row SeriesRow) (db.UpsertScanSeriesParams, error) {
	categories, err := categoriesJSON(row.Categories)
	if err != nil {
		return db.UpsertScanSeriesParams{}, err
	}
	return db.UpsertScanSeriesParams{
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
	}, nil
}

// DispatchClaimTTL bounds a persisted dispatch lease without a heartbeat.
const DispatchClaimTTL = 2 * time.Minute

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
