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
	row.ActiveScanID = ""
	row.LastCompletedAt = completedAt

	switch scan.Status {
	case api.CodeScanStatusComplete:
		row.ConsecutiveFailures = 0
		row.ClearUnavailable()
		row.DispatchPaths = nil
		// The next delta starts at this generation regardless of scan coverage.
		row.LastCoveredSnapshotID = scan.SourceSnapshotID
		row.LastCoveredExecutionFingerprint = scan.ExecutionFingerprint
		if scanbase.EstablishesAuthority(scan) {
			row.LastSuccessfulScanID = scan.ID
		}
		if behind && !row.WantsDispatch() {
			row.DesiredTrigger = api.ScanTriggerAuthorityRefresh
		}
	case api.CodeScanStatusFailed, api.CodeScanStatusTimedOut:
		if err := p.requeueOwedBaselineLocked(ctx, row, scan); err != nil {
			return err
		}
	case api.CodeScanStatusCanceled:
		switch {
		case row.DesiredPassID != "":
			// Stopped in favour of a waiting full pass: carry owed paths onto the pass.
			row.DesiredPaths = unionOwedPaths(row.DesiredPaths, owedPathsForTerminal(row, scan))
			row.DispatchPaths = nil
		case scan.FailureCode == scanbase.FailureInterrupted:
			// Interrupted by host shutdown: keep owed work for the next start.
			if err := p.requeueOwedBaselineLocked(ctx, row, scan); err != nil {
				return err
			}
		default:
			// Stopped by a person: record this generation as baseline so the
			// canceled scan does not restart by itself.
			_, state, err := lookupBaselineSnapshot(ctx, p.c.Coordinator.SnapshotStore(), row.LastCoveredSnapshotID)
			switch state {
			case baselineUnknown:
				return err
			case baselineGone:
				if scan.SourceSnapshotID != "" {
					row.LastCoveredSnapshotID = scan.SourceSnapshotID
					row.LastCoveredExecutionFingerprint = scan.ExecutionFingerprint
				}
			case baselineThere:
			}
			row.DispatchPaths = nil
		}
	case api.CodeScanStatusSuperseded:
		if row.DesiredPassID != "" {
			row.DesiredPaths = unionOwedPaths(row.DesiredPaths, owedPathsForTerminal(row, scan))
		}
		row.DispatchPaths = nil
	case api.CodeScanStatusPending, api.CodeScanStatusRunning:
	}
	return p.storeLocked(ctx, row)
}

func (p seriesPlanner) requeueOwedBaselineLocked(ctx context.Context, row *scanbase.SeriesRow, scan api.CodeScan) error {
	owed := owedPathsForTerminal(row, scan)
	if row.DesiredPassID != "" {
		row.DesiredPaths = unionOwedPaths(row.DesiredPaths, owed)
		row.DispatchPaths = nil
		return nil
	}
	_, state, err := lookupBaselineSnapshot(ctx, p.c.Coordinator.SnapshotStore(), row.LastCoveredSnapshotID)
	switch state {
	case baselineUnknown:
		return err
	case baselineThere:
		row.DispatchPaths = nil
		return nil
	case baselineGone:
	}
	row.DispatchPaths = nil
	if len(owed) == 0 {
		return nil
	}
	row.DesiredPaths = unionOwedPaths(row.DesiredPaths, owed)
	trigger := api.ScanTriggerWriteBurst
	if hasWholeTreePath(owed) {
		trigger = api.ScanTriggerAuthorityRefresh
	}
	row.DesiredTrigger = strongerTrigger(row.DesiredTrigger, trigger)
	armBackoff(row, cadenceCfg(p.c), nowUTC(p.c))
	return nil
}

func owedPathsForTerminal(row *scanbase.SeriesRow, scan api.CodeScan) []string {
	if hasWholeTreePath(row.DispatchPaths) {
		return []string{wholeTreeOwedPath}
	}
	if scan.TargetKind == api.ScanTargetPaths {
		if expanded := unionSorted(scan.TargetPaths, scan.DeletedPaths); len(expanded) > 0 {
			return expanded
		}
	}
	return row.DispatchPaths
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
