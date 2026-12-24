package cadence

import (
	"context"
	"log/slog"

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
	if scanbase.SelectedScanners(ctx, p.c.Registry, row.CanonicalPath).State(row.ScannerID) == scanbase.ScannerNotSelected {
		return p.retireLocked(ctx, *row)
	}
	completedAt := nowUTC(p.c)
	if scan.CompletedAt != nil {
		completedAt = scan.CompletedAt.UTC()
	}
	settle := func(row *scanbase.SeriesRow) bool {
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
			if !row.WantsDispatch() {
				dropComparablePaths(row)
			}
		}
		return true
	}
	if !scanbase.WorkStillOwed(scan) {
		return p.storeLocked(ctx, settle, row)
	}
	pass, err := p.c.fullPasses.FullPass(ctx, scan.AssessmentID)
	if err != nil {
		return err
	}
	if pass != nil {
		return fullPassAdmission(p).oweAgainLocked(ctx, row, *pass, settle)
	}
	return p.storeLocked(ctx, func(row *scanbase.SeriesRow) bool {
		if !settle(row) {
			return false
		}
		// The comparison with the baseline, or the kept paths, name what the scan
		// would have covered.
		p.wantRefresh(row, cadenceCfg(p.c).RefreshSettle())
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
