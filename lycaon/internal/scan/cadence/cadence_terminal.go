package cadence

import (
	"context"
	"log/slog"
	"slices"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/pkg/api"
)

// OnTerminal settles the series; its store notification wakes the cadence runner.
func (c *Service) OnTerminal(ctx context.Context, scan api.CodeScan) {
	if !configured(c) {
		return
	}
	if err := (seriesPlanner{c: c}).settleTerminal(ctx, scan); err != nil {
		slog.WarnContext(ctx, "settle scan series", "scan_id", scan.ID, "error", err)
		return
	}
}

func (p seriesPlanner) settleTerminal(ctx context.Context, scan api.CodeScan) error {
	behind := scan.Status == api.CodeScanStatusComplete && p.scanGenerationBehind(ctx, scan)
	p.c.mu.Lock()
	defer p.c.mu.Unlock()
	row, err := p.c.series.SeriesByActiveScan(ctx, scan.ID)
	if err != nil || row == nil {
		return err
	}
	if selected, err := scanbase.ListSelectedScanners(ctx, p.c.Registry, row.CanonicalPath); err != nil {
		slog.WarnContext(ctx, "scanner selection unreadable; keeping cadence series rather than deleting it",
			"component", "scan_cadence", "path", row.CanonicalPath, "scanner_id", row.ScannerID, "error", err)
	} else if !slices.ContainsFunc(selected, func(meta scanbase.ScannerMeta) bool { return meta.ID == row.ScannerID }) {
		return p.c.series.DeleteSeries(ctx, row.CanonicalPath, row.ScannerID)
	}
	completedAt := nowUTC(p.c)
	if scan.CompletedAt != nil {
		completedAt = scan.CompletedAt.UTC()
	}
	return p.storeLocked(ctx, func(row *scanbase.SeriesRow) bool {
		if row.ActiveScanID != scan.ID {
			return false
		}
		row.ActiveScanID = ""
		row.LastCompletedAt = completedAt

		if scan.Status == api.CodeScanStatusComplete {
			row.ConsecutiveFailures = 0
			row.ClearUnavailable()
			// The next delta starts at this generation regardless of scan coverage.
			row.LastCoveredSnapshotID = scan.SourceSnapshotID
			row.LastCoveredExecutionFingerprint = scan.ExecutionFingerprint
			if scanbase.EstablishesAuthority(scan) {
				row.LastSuccessfulScanID = scan.ID
			}
			if behind && !row.WantsDispatch() {
				row.DesiredTrigger = api.ScanTriggerAuthorityRefresh
			}
		}
		return true
	}, row)
}

func (p seriesPlanner) scanGenerationBehind(ctx context.Context, scan api.CodeScan) bool {
	store := p.c.Coordinator.SnapshotStore()
	if store == nil || scan.SourceSnapshotID == "" {
		return false
	}
	refresh, err := store.RefreshPending(ctx, scan.SourceSnapshotID)
	if err != nil {
		slog.WarnContext(ctx, "check scan generation coverage", "scan_id", scan.ID, "error", err)
		return true
	}
	return refresh
}

func (p seriesPlanner) reconcileActive(ctx context.Context) {
	rows, err := p.c.series.ListActiveSeries(ctx)
	if err != nil {
		slog.WarnContext(ctx, "list active scan series", "error", err)
		return
	}
	for _, row := range rows {
		scan, getErr := p.c.reads.Get(ctx, row.ActiveScanID)
		if getErr != nil {
			slog.WarnContext(ctx, "read active scan series member", "scan_id", row.ActiveScanID, "error", getErr)
			continue
		}
		if scan != nil && scanbase.StatusTerminal(scan.Status) {
			p.c.OnTerminal(ctx, *scan)
		}
	}
}
