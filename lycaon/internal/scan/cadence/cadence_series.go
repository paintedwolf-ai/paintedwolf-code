package cadence

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/project"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	"github.com/lycaon/lycaon/pkg/api"
)

type seriesPlanner struct {
	c *Service
}

// rootsLocked returns attached project roots together with any roots that still
// have persisted series rows, plus whether any attached root could not be resolved.
func (p seriesPlanner) rootsLocked(ctx context.Context) ([]string, bool, error) {
	stored, err := p.c.series.ListRoots(ctx)
	if err != nil {
		return nil, false, err
	}
	seen := make(map[string]struct{}, len(stored))
	out := make([]string, 0, len(stored))
	add := func(path string) {
		if path == "" {
			return
		}
		if _, ok := seen[path]; ok {
			return
		}
		seen[path] = struct{}{}
		out = append(out, path)
	}
	for _, root := range stored {
		add(root)
	}
	unresolved := false
	if p.c.AttachedRoots != nil {
		attached, err := p.c.AttachedRoots(ctx)
		if err != nil {
			return nil, false, err
		}
		var seenMissing map[string]struct{}
		for _, root := range attached {
			canonical, err := scanbase.CanonicalPath(root)
			if err != nil {
				if isMissingRootErr(err) {
					if seenMissing == nil {
						seenMissing = make(map[string]struct{})
					}
					seenMissing[root] = struct{}{}
					if _, logged := p.c.missingRoots[root]; !logged {
						slog.WarnContext(ctx, "attached scan root is missing", "component", "scan_cadence", "path", root, "error", err)
					}
					continue
				}
				slog.WarnContext(ctx, "skip unreadable attached scan root", "component", "scan_cadence", "path", root, "error", err)
				unresolved = true
				continue
			}
			add(canonical)
		}
		p.c.missingRoots = seenMissing
	}
	sort.Strings(out)
	return out, unresolved, nil
}

// syncLocked matches the root's series to the selected scanners. While the
// selection can't be read, none is added or retired.
func (p seriesPlanner) syncLocked(ctx context.Context, canonical string) ([]scanbase.SeriesRow, error) {
	if p.c.roots.isRetired(canonical) {
		return nil, nil
	}
	// Scans serve agents, so a root agents do not use is never scheduled.
	if refused, _ := confine.AttachedWriteRootRefused(canonical); refused {
		return nil, nil
	}
	selection := scanbase.SelectedScanners(ctx, p.c.Registry, canonical)
	var unread error
	selected := selection.Scanners(func(cause *scancatalog.UnreadSelectionError) { unread = cause })
	stored, err := p.c.series.ListSeriesForPath(ctx, canonical)
	if err != nil {
		return nil, err
	}
	storedByID := make(map[string]scanbase.SeriesRow, len(stored))
	now := nowUTC(p.c)
	var retire []string
	var clearActive []scanbase.SeriesRow
	for i := range stored {
		storedByID[stored[i].ScannerID] = stored[i]
		if selection.State(stored[i].ScannerID) == scanbase.ScannerNotSelected {
			if stored[i].ActiveScanID != "" {
				row := stored[i]
				row.DesiredPassID = ""
				row.DesiredPaths = nil
				row.DesiredTrigger = ""
				row.DirtySinceAt = time.Time{}
				row.DueAt = time.Time{}
				row.MaxDueAt = time.Time{}
				releaseClaim(&row)
				row.UpdatedAt = now
				clearActive = append(clearActive, row)
			} else {
				retire = append(retire, stored[i].ScannerID)
			}
		}
	}
	for _, row := range clearActive {
		if err := p.c.series.ClearSeriesDemand(ctx, row); err != nil {
			return nil, err
		}
	}
	rows := make([]*scanbase.SeriesRow, 0, len(selected))
	var changed []*scanbase.SeriesRow
	for _, scanner := range selected {
		existing, ok := storedByID[scanner.ID]
		var row *scanbase.SeriesRow
		if ok {
			row = &existing
		} else {
			// NoteTree initializes the file-count baseline on its first observation.
			row = &scanbase.SeriesRow{CanonicalPath: canonical, ScannerID: scanner.ID}
		}
		recategorized := !scanbase.SameCategories(row.Categories, scanner.Categories)
		if recategorized {
			row.Categories = append([]api.ScanCategory(nil), scanner.Categories...)
		}
		cleared, err := clearAvailabilityIfRecoveredLocked(ctx, p.c, row)
		if err != nil {
			return nil, err
		}
		if !ok || cleared || p.keepDue(row, now) || recategorized {
			changed = append(changed, row)
		}
		rows = append(rows, row)
	}
	if err := p.syncStoreLocked(ctx, canonical, retire, changed...); err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, unread
	}
	out := make([]scanbase.SeriesRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, *row)
	}
	return out, unread
}

// keepStoredWhenUnread lets callers that act on an already-known root continue
// with its stored scanners while the selection file cannot be read.
func keepStoredWhenUnread(series []scanbase.SeriesRow, err error) ([]scanbase.SeriesRow, error) {
	var unread *scancatalog.UnreadSelectionError
	if len(series) > 0 && errors.As(err, &unread) {
		return series, nil
	}
	return series, err
}

func (p seriesPlanner) prepareSeriesRowsLocked(rows []*scanbase.SeriesRow) []scanbase.SeriesRow {
	now := nowUTC(p.c)
	stored := make([]scanbase.SeriesRow, 0, len(rows))
	for _, row := range rows {
		p.keepDue(row, now)
		row.UpdatedAt = now
		stored = append(stored, *row)
	}
	return stored
}

// syncStoreLocked deletes deselected scanners and stores changed rows in one
// transaction, keeping every stored row's due time valid.
func (p seriesPlanner) syncStoreLocked(ctx context.Context, canonical string, retire []string, rows ...*scanbase.SeriesRow) error {
	return p.c.series.SyncSeries(ctx, canonical, retire, p.prepareSeriesRowsLocked(rows))
}

// storeLocked writes updated series rows in one transaction, keeping each row's
// due time valid; selection sync uses syncStoreLocked to combine deletes with upserts.
func (p seriesPlanner) storeLocked(ctx context.Context, rows ...*scanbase.SeriesRow) error {
	return p.c.series.UpsertSeries(ctx, p.prepareSeriesRowsLocked(rows)...)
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

// resume brings every attached folder to the saved selection and makes stored
// work due that an earlier process held back for a fault only it knew.
func (p seriesPlanner) resume(ctx context.Context) error {
	p.c.mu.Lock()
	defer p.c.mu.Unlock()
	if p.c.resumed && !p.missingRootChangedLocked() {
		return nil
	}
	return p.reconcileSelectionLocked(ctx, true)
}

func (p seriesPlanner) missingRootChangedLocked() bool {
	for root := range p.c.missingRoots {
		if _, err := scanbase.CanonicalPath(root); !isMissingRootErr(err) {
			return true
		}
	}
	return false
}

func isMissingRootErr(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, project.ErrPathNotFound)
}

// reconcileSelectionLocked runs one pass over every attached folder to match
// the saved selection. It marks the schedule open at entry and only sets
// resumed when the entire pass completes without unresolved roots or faults.
func (p seriesPlanner) reconcileSelectionLocked(ctx context.Context, keepHeld bool) error {
	p.c.resumed = false
	roots, unresolved, err := p.rootsLocked(ctx)
	if err != nil {
		return err
	}
	now := nowUTC(p.c)
	var held []*scanbase.SeriesRow
	var faults []error
	for _, root := range roots {
		if _, err := p.syncLocked(ctx, root); err != nil {
			var unread *scancatalog.UnreadSelectionError
			if errors.As(err, &unread) {
				unresolved = true
				if keepHeld {
					rows, listErr := p.c.series.ListSeriesForPath(ctx, root)
					if listErr != nil {
						return listErr
					}
					for i := range rows {
						if p.keepDue(&rows[i], now) {
							held = append(held, &rows[i])
						}
					}
				} else {
					faults = append(faults, fmt.Errorf("%s: %w", root, err))
				}
				continue
			}
			if keepHeld {
				return err
			}
			faults = append(faults, fmt.Errorf("%s: %w", root, err))
		}
	}
	if keepHeld {
		if err := p.storeLocked(ctx, held...); err != nil {
			return err
		}
	}
	if !unresolved && len(faults) == 0 {
		p.c.resumed = true
	}
	return errors.Join(faults...)
}

// retireLocked deletes a deselected scanner's row, also while its scan runs: that
// scan keeps its result, and a stored row always means a selected scanner.
func (p seriesPlanner) retireLocked(ctx context.Context, row scanbase.SeriesRow) error {
	return p.c.series.DeleteSeries(ctx, row.CanonicalPath, row.ScannerID)
}

// requestFullLocked makes the series owe passID its full scan without
// overwriting an older waiting pass, while keeping owed paths until covered.
func (p seriesPlanner) requestFullLocked(ctx context.Context, row *scanbase.SeriesRow, passID string, trigger api.ScanTrigger) error {
	if row == nil {
		return nil
	}
	row.ClearUnavailable()
	if row.DesiredPassID == "" {
		row.DesiredPassID = passID
	}
	row.DesiredTrigger = strongerTrigger(row.DesiredTrigger, trigger)
	p.arm(row, nowUTC(p.c), 0)
	return p.storeLocked(ctx, row)
}

// planRefresh marks row as needing a generation delta, or a baseline if none exists.
func (p seriesPlanner) planRefresh(row *scanbase.SeriesRow, now time.Time, delay time.Duration) {
	if row == nil {
		return
	}
	row.DesiredTrigger = strongerTrigger(row.DesiredTrigger, api.ScanTriggerAuthorityRefresh)
	p.arm(row, now, delay)
}

// planWholeTree records durable whole-tree write demand so a scanner without a
// baseline (or with a missing baseline snapshot) runs a full scan instead of
// dropping the changes, even across a restart.
func (p seriesPlanner) planWholeTree(row *scanbase.SeriesRow, now time.Time, delay time.Duration) {
	if row == nil {
		return
	}
	row.DesiredPaths = []string{wholeTreeOwedPath}
	p.planRefresh(row, now, delay)
}

func (p seriesPlanner) planPaths(row *scanbase.SeriesRow, paths []string, now time.Time, delay time.Duration) {
	if row == nil || len(paths) == 0 {
		return
	}
	if burstIsWholeTree(paths, row.LastFileCount, cadenceCfg(p.c)) {
		// Too many paths to carry individually; keep durable whole-tree demand.
		p.planWholeTree(row, now, delay)
		return
	}
	row.DesiredPaths = unionOwedPaths(row.DesiredPaths, paths)
	if row.DesiredPassID == "" {
		row.DesiredTrigger = strongerTrigger(row.DesiredTrigger, api.ScanTriggerWriteBurst)
	}
	p.arm(row, now, delay)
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
	// A write settles before it is scanned; neither a requested pass nor a missing baseline waits for it.
	if (row.DesiredPassID != "" || row.LastCoveredSnapshotID == "") && !row.DueAt.IsZero() && due.After(row.DueAt) {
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
