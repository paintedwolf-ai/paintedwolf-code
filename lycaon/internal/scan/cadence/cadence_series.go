package cadence

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/pkg/api"
)

type seriesPlanner struct {
	c *Service
}

// syncLocked matches the root's series to the selected scanners. While the
// selection can't be read, the stored scanners stay as they are.
func (p seriesPlanner) syncLocked(ctx context.Context, canonical string) ([]scanbase.SeriesRow, error) {
	if p.c.roots.isRetired(canonical) {
		return nil, nil
	}
	// Scans serve agents, so a root agents do not use is never scheduled.
	if refused, _ := confine.AttachedWriteRootRefused(canonical); refused {
		return nil, nil
	}
	selected, unread := scanbase.ListSelectedScanners(ctx, p.c.Registry, canonical)
	if unread != nil {
		rows, err := p.c.series.ListSeriesForPath(ctx, canonical)
		if err == nil && len(rows) == 0 {
			err = unread
		}
		return rows, err
	}
	selectedIDs := make(map[string]struct{}, len(selected))
	for _, scanner := range selected {
		selectedIDs[scanner.ID] = struct{}{}
	}
	if err := p.retireUnselectedLocked(ctx, canonical, selectedIDs); err != nil {
		return nil, err
	}
	now := nowUTC(p.c)
	categories := make(map[string][]api.ScanCategory, len(selected))
	rows := make([]*scanbase.SeriesRow, 0, len(selected))
	var changed []*scanbase.SeriesRow
	for _, scanner := range selected {
		row, err := p.c.series.GetSeries(ctx, canonical, scanner.ID)
		if err != nil {
			return nil, err
		}
		if row == nil {
			// NoteTree initializes the file-count baseline on its first observation.
			row = &scanbase.SeriesRow{CanonicalPath: canonical, ScannerID: scanner.ID}
		}
		categories[scanner.ID] = append([]api.ScanCategory(nil), scanner.Categories...)
		recategorized := !scanbase.SameCategories(row.Categories, scanner.Categories)
		if recategorized {
			row.Categories = categories[scanner.ID]
		}
		if _, err := refreshAvailabilityLocked(ctx, p.c, row); err != nil {
			return nil, err
		}
		if p.keepDue(row, now) || recategorized {
			changed = append(changed, row)
		}
		rows = append(rows, row)
	}
	if err := p.storeLocked(ctx, func(row *scanbase.SeriesRow) bool {
		row.Categories = categories[row.ScannerID]
		return true
	}, changed...); err != nil {
		return nil, err
	}
	out := make([]scanbase.SeriesRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, *row)
	}
	return out, nil
}

// storeLocked is the only way the schedule writes rows: all or none, each with
// its due time. change works on the row as stored at that moment and reports
// whether it changed it; rows then hold what is stored.
func (p seriesPlanner) storeLocked(ctx context.Context, change func(*scanbase.SeriesRow) bool, rows ...*scanbase.SeriesRow) error {
	now := nowUTC(p.c)
	return p.c.series.ChangeSeries(ctx, func(row *scanbase.SeriesRow) bool {
		if !change(row) {
			return false
		}
		p.keepDue(row, now)
		row.UpdatedAt = now
		return true
	}, rows...)
}

// keepDue makes a scanner with work due, unless it is claimed or has a known
// fault. A scanner without a baseline or a running scan always has work: it
// records the baseline.
func (p seriesPlanner) keepDue(row *scanbase.SeriesRow, now time.Time) bool {
	owesBaseline := row.LastCoveredSnapshotID == "" && row.ActiveScanID == ""
	if !row.DueAt.IsZero() || row.DispatchToken != "" || row.Unavailable() || (!owesBaseline && !row.WantsDispatch()) {
		return false
	}
	if owesBaseline {
		row.DesiredTrigger = strongerTrigger(row.DesiredTrigger, api.ScanTriggerAuthorityRefresh)
	}
	p.arm(row, now, 0)
	return true
}

// resume makes stored work due that an earlier process held back for a fault
// only it knew.
func (p seriesPlanner) resume(ctx context.Context) error {
	p.c.mu.Lock()
	defer p.c.mu.Unlock()
	if p.c.resumed {
		return nil
	}
	roots, err := p.c.series.ListRoots(ctx)
	if err != nil {
		return err
	}
	now := nowUTC(p.c)
	var held []*scanbase.SeriesRow
	for _, root := range roots {
		rows, err := p.c.series.ListSeriesForPath(ctx, root)
		if err != nil {
			return err
		}
		for i := range rows {
			if p.keepDue(&rows[i], now) {
				held = append(held, &rows[i])
			}
		}
	}
	if err := p.storeLocked(ctx, func(row *scanbase.SeriesRow) bool {
		return p.keepDue(row, now)
	}, held...); err != nil {
		return err
	}
	p.c.resumed = true
	return nil
}

func (p seriesPlanner) retireUnselectedLocked(ctx context.Context, canonical string, selected map[string]struct{}) error {
	rows, err := p.c.series.ListSeriesForPath(ctx, canonical)
	if err != nil {
		return err
	}
	for i := range rows {
		if _, ok := selected[rows[i].ScannerID]; ok {
			continue
		}
		if err := p.retireLocked(ctx, &rows[i]); err != nil {
			return err
		}
	}
	return nil
}

// retireLocked deletes an idle deselected series or clears its pending demand while active.
func (p seriesPlanner) retireLocked(ctx context.Context, row *scanbase.SeriesRow) error {
	if row.ActiveScanID == "" {
		return p.c.series.DeleteSeries(ctx, row.CanonicalPath, row.ScannerID)
	}
	return p.storeLocked(ctx, func(row *scanbase.SeriesRow) bool {
		clearSeriesDemand(row)
		return true
	}, row)
}

func clearSeriesDemand(row *scanbase.SeriesRow) {
	row.DesiredPassID = ""
	row.DesiredPaths = nil
	row.DesiredTrigger = ""
	row.DirtySinceAt = time.Time{}
	row.DueAt = time.Time{}
	row.MaxDueAt = time.Time{}
	releaseClaim(row)
}

// requestFullLocked makes the series owe passID its full scan and folds in pending paths.
func (p seriesPlanner) requestFullLocked(ctx context.Context, row *scanbase.SeriesRow, passID string, trigger api.ScanTrigger) error {
	if row == nil {
		return nil
	}
	return p.storeLocked(ctx, func(row *scanbase.SeriesRow) bool {
		row.ClearUnavailable()
		row.DesiredPassID = passID
		row.DesiredPaths = nil
		row.DesiredTrigger = strongerTrigger(row.DesiredTrigger, trigger)
		p.arm(row, nowUTC(p.c), 0)
		return true
	}, row)
}

// requestRefreshLocked requests a generation delta, or a baseline if none exists.
// The delta of a whole tree replaces the pending paths.
func (p seriesPlanner) requestRefreshLocked(ctx context.Context, row *scanbase.SeriesRow, delay time.Duration, wholeTree bool) error {
	if row == nil {
		return nil
	}
	return p.storeLocked(ctx, func(row *scanbase.SeriesRow) bool {
		if wholeTree {
			row.DesiredPaths = nil
		}
		row.DesiredTrigger = strongerTrigger(row.DesiredTrigger, api.ScanTriggerAuthorityRefresh)
		p.arm(row, nowUTC(p.c), delay)
		return true
	}, row)
}

func (p seriesPlanner) requestPathsLocked(ctx context.Context, row *scanbase.SeriesRow, paths []string, delay time.Duration) error {
	if row == nil || len(paths) == 0 {
		return nil
	}
	if burstIsWholeTree(paths, row.LastFileCount, cadenceCfg(p.c)) {
		// Too many paths to carry; the generation diff names them exactly.
		return p.requestRefreshLocked(ctx, row, delay, true)
	}
	return p.storeLocked(ctx, func(row *scanbase.SeriesRow) bool {
		if row.DesiredPassID == "" {
			row.DesiredPaths = unionSorted(row.DesiredPaths, paths)
			row.DesiredTrigger = strongerTrigger(row.DesiredTrigger, api.ScanTriggerWriteBurst)
		}
		p.arm(row, nowUTC(p.c), delay)
		return true
	}, row)
}

// Claimed rows retain pending work until the claim is released.
func (p seriesPlanner) arm(row *scanbase.SeriesRow, now time.Time, delay time.Duration) {
	if row.DispatchToken != "" || row.Unavailable() {
		return
	}
	if row.DirtySinceAt.IsZero() {
		row.DirtySinceAt = now
		row.MaxDueAt = now.Add(cadenceCfg(p.c).MaxDefer())
	}
	due := now.Add(delay)
	if !row.MaxDueAt.IsZero() && due.After(row.MaxDueAt) {
		due = row.MaxDueAt
	}
	if row.ConsecutiveFailures > 0 && !row.DueAt.IsZero() && due.Before(row.DueAt) {
		due = row.DueAt
	}
	// Later changes are compared with the baseline, so a change does not delay it.
	if row.LastCoveredSnapshotID == "" && !row.DueAt.IsZero() && due.After(row.DueAt) {
		due = row.DueAt
	}
	row.DueAt = due
}

func (p seriesPlanner) rearmHeldDesireLocked(row *scanbase.SeriesRow) {
	if row.DispatchToken != "" || !row.WantsDispatch() {
		return
	}
	cfg := cadenceCfg(p.c)
	delay := cfg.WriteBurstSettle()
	switch {
	case row.DesiredPassID != "":
		// An explicit pass is due as soon as its members are free.
		delay = 0
	case row.DesiredTrigger != api.ScanTriggerWriteBurst:
		delay = cfg.RefreshSettle()
	}
	p.arm(row, nowUTC(p.c), delay)
}

// scopedLandedPaths filters to capture scope; the root path requests a generation refresh.
func (p seriesPlanner) scopedLandedPaths(ctx context.Context, canonical string, paths []string) ([]string, bool, error) {
	if p.c.Scopes == nil {
		changed, err := scanbase.NormalizeLandedPaths(canonical, paths)
		return changed, false, err
	}
	scope := p.c.Scopes.Capture(ctx, canonical)
	out := make([]string, 0, len(paths))
	seen := make(map[string]struct{}, len(paths))
	for _, raw := range paths {
		clean := strings.TrimSpace(filepath.ToSlash(raw))
		if clean == "." || clean == "" || clean == canonical {
			return nil, true, nil
		}
		rel, ok := scanbase.BoundRelUnderRoot(canonical, raw)
		if !ok {
			continue
		}
		if _, exists := seen[rel]; exists {
			continue
		}
		seen[rel] = struct{}{}
		isDir := false
		if info, err := os.Lstat(filepath.Join(canonical, filepath.FromSlash(rel))); err == nil {
			isDir = info.IsDir()
		}
		if !scope.AdmitPath(rel, isDir) {
			continue
		}
		out = append(out, rel)
	}
	return out, false, nil
}

func strongerTrigger(existing, incoming api.ScanTrigger) api.ScanTrigger {
	if triggerRank(incoming) > triggerRank(existing) {
		return incoming
	}
	return existing
}

// triggerRank names every trigger, so a new one fails the exhaustive lint.
func triggerRank(trigger api.ScanTrigger) int {
	switch trigger {
	case api.ScanTriggerManual, api.ScanTriggerScanPack, api.ScanTriggerPhaseEnter:
		return 3
	case api.ScanTriggerAuthorityRefresh:
		return 2
	case api.ScanTriggerWriteBurst:
		return 1
	case api.ScanTriggerLandedChange:
	}
	return 0
}
