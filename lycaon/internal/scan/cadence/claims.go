package cadence

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	"github.com/lycaon/lycaon/internal/workcount"
	"github.com/lycaon/lycaon/pkg/api"
)

type claimBook struct {
	c *Service
}

type rootDispatchPlan struct {
	ready   []*scanbase.SeriesRow
	checkAt time.Time
}

func (p *rootDispatchPlan) wantAt(at time.Time) {
	if at.IsZero() {
		return
	}
	if p.checkAt.IsZero() || at.Before(p.checkAt) {
		p.checkAt = at
	}
}

// evaluateRootLocked is the single decision for whether a root's scheduled rows
// can start now and, if held back, when the cadence should look again.
func (b claimBook) evaluateRootLocked(ctx context.Context, canonical string, rows []scanbase.SeriesRow, now time.Time, mutate bool) (rootDispatchPlan, error) {
	if b.c.roots.isRetired(canonical) || len(rows) == 0 {
		return rootDispatchPlan{}, nil
	}
	selection := scanbase.SelectedScanners(ctx, b.c.Registry, canonical)
	open, err := b.c.reads.OpenScansForPath(ctx, canonical)
	if err != nil {
		return rootDispatchPlan{}, err
	}
	openByScanner := make(map[string]api.CodeScan, len(open))
	for _, scan := range open {
		if scan.ScannerID != "" {
			openByScanner[scan.ScannerID] = scan
		}
	}
	planner := seriesPlanner(b)
	retryAt := now.Add(cadenceCfg(b.c).WriteBurstSettle())
	var plan rootDispatchPlan
	candidates := make([]*scanbase.SeriesRow, 0, len(rows))
	owed := make(map[string]int)
	free := make(map[string]int)
	for i := range rows {
		row := &rows[i]
		switch selection.State(row.ScannerID) {
		case scanbase.ScannerNotSelected:
			if mutate {
				if err := planner.retireLocked(ctx, *row); err != nil {
					return rootDispatchPlan{}, err
				}
			}
			continue
		case scanbase.SelectionNotKnown:
			// Its full pass waits for it; retry after the settle delay.
			if row.DesiredPassID != "" {
				owed[row.DesiredPassID]++
			}
			if !row.DueAt.IsZero() {
				if row.DueAt.After(now) {
					plan.wantAt(row.DueAt)
				} else {
					plan.wantAt(retryAt)
				}
			} else if row.DispatchToken != "" {
				if leaseEnd := row.ClaimHeartbeatAt.Add(scanbase.DispatchClaimTTL); leaseEnd.After(now) {
					plan.wantAt(leaseEnd)
				} else {
					plan.wantAt(retryAt)
				}
			}
			continue
		case scanbase.ScannerSelected:
		}
		if mutate {
			if err := refreshAvailabilityLocked(ctx, b.c, row); err != nil {
				return rootDispatchPlan{}, err
			}
		}
		if row.Unavailable() {
			continue
		}
		if row.DispatchToken != "" {
			leaseEnd := row.ClaimHeartbeatAt.Add(scanbase.DispatchClaimTTL)
			if now.Before(leaseEnd) {
				if row.DesiredPassID != "" {
					owed[row.DesiredPassID]++
				}
				plan.wantAt(leaseEnd)
				continue
			}
			if !mutate {
				plan.ready = append(plan.ready, row)
				continue
			}
			slog.WarnContext(ctx, "scan dispatch claim recovered", "component", "scan_cadence",
				"path", canonical, "scanner_id", row.ScannerID, "last_heartbeat_at", row.ClaimHeartbeatAt)
			restoreFrozenDispatch(row, now)
			if err := planner.storeLocked(ctx, row); err != nil {
				return rootDispatchPlan{}, err
			}
		}
		if row.DesiredPassID != "" {
			owed[row.DesiredPassID]++
		}
		if row.DueAt.IsZero() {
			continue
		}
		if active, found := openByScanner[row.ScannerID]; found {
			if mutate && row.ActiveScanID == "" && scanbase.ProactiveTrigger(active.Trigger) {
				row.ActiveScanID = active.ID
				if err := planner.storeLocked(ctx, row); err != nil {
					return rootDispatchPlan{}, err
				}
			}
			continue
		}
		if row.DueAt.After(now) {
			plan.wantAt(row.DueAt)
			continue
		}
		if row.DesiredPassID != "" {
			free[row.DesiredPassID]++
		}
		candidates = append(candidates, row)
	}
	for _, row := range candidates {
		if row.DesiredPassID != "" && free[row.DesiredPassID] < owed[row.DesiredPassID] {
			continue
		}
		plan.ready = append(plan.ready, row)
	}
	return plan, nil
}

// Claim all full-pass members together so they read one generation.
func (b claimBook) claimDueSeries(ctx context.Context, canonical string) ([]scanbase.SeriesRow, error) {
	b.c.mu.Lock()
	defer b.c.mu.Unlock()
	if b.c.roots.isRetired(canonical) {
		return nil, nil
	}
	rows, err := b.c.series.ListSeriesForPath(ctx, canonical)
	if err != nil {
		return nil, err
	}
	now := nowUTC(b.c)
	plan, err := b.evaluateRootLocked(ctx, canonical, rows, now, true)
	if err != nil {
		return nil, err
	}
	planner := seriesPlanner(b)
	claimed := make([]scanbase.SeriesRow, 0, len(plan.ready))
	for _, row := range plan.ready {
		row.DispatchToken = uuid.NewString()
		row.ClaimHeartbeatAt = now
		row.DispatchPassID = row.DesiredPassID
		row.DispatchPaths = unionOwedPaths(row.DispatchPaths, row.DesiredPaths)
		row.DispatchTrigger = row.DesiredTrigger
		row.DesiredPassID = ""
		row.DesiredPaths = nil
		row.DesiredTrigger = ""
		row.DirtySinceAt = time.Time{}
		row.DueAt = time.Time{}
		row.MaxDueAt = time.Time{}
		if err := planner.storeLocked(ctx, row); err != nil {
			return claimed, err
		}
		claimed = append(claimed, *row)
	}
	return claimed, nil
}

func (b claimBook) heartbeatClaims(ctx context.Context, claimed []scanbase.SeriesRow) func() {
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(dispatchHeartbeatEvery)
		defer ticker.Stop()
		tick := workcount.StartPeriodic("scan/cadence.claimBook.heartbeatClaims", dispatchHeartbeatEvery)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				tick.Wake()
				now := nowUTC(b.c)
				for _, row := range claimed {
					if err := b.c.series.HeartbeatClaim(ctx, row, now); err != nil {
						slog.WarnContext(ctx, "heartbeat scan dispatch claim", "scanner_id", row.ScannerID, "error", err)
					}
				}
			}
		}
	}()
	return func() {
		close(done)
		<-stopped
	}
}

func releaseClaimKeepingPaths(row *scanbase.SeriesRow) {
	row.DispatchToken = ""
	row.ClaimHeartbeatAt = time.Time{}
	row.DispatchPassID = ""
	row.DispatchTrigger = ""
}

func releaseClaim(row *scanbase.SeriesRow) {
	releaseClaimKeepingPaths(row)
	row.DispatchPaths = nil
}

// holdDispatchedDesire restores released claim work unless superseded by a newer pass.
func holdDispatchedDesire(row *scanbase.SeriesRow) {
	if row.DesiredPassID == "" {
		row.DesiredPassID = row.DispatchPassID
	}
	row.DesiredPaths = unionOwedPaths(row.DesiredPaths, row.DispatchPaths)
	row.DesiredTrigger = strongerTrigger(row.DesiredTrigger, row.DispatchTrigger)
}

// abandonClaimLocked gives up a dispatch claim and hands any owed paths back
// to the row. When keepDesire is true, the claim's pass and trigger are also
// restored.
func abandonClaimLocked(row *scanbase.SeriesRow, keepDesire bool) {
	if keepDesire {
		holdDispatchedDesire(row)
	} else {
		row.DesiredPaths = unionOwedPaths(row.DesiredPaths, row.DispatchPaths)
	}
	releaseClaim(row)
}

// restoreFrozenDispatch returns an expired claim to pending work, due immediately.
func restoreFrozenDispatch(row *scanbase.SeriesRow, now time.Time) {
	abandonClaimLocked(row, true)
	if row.DirtySinceAt.IsZero() {
		row.DirtySinceAt = now
	}
	row.DueAt = now
}

func (b claimBook) finishDispatch(ctx context.Context, claimed scanbase.SeriesRow, record *api.CodeScan) error {
	if record == nil {
		return fmt.Errorf("scanner %s enqueue returned no scan", claimed.ScannerID)
	}
	planner := seriesPlanner(b)
	b.c.mu.Lock()
	row, err := b.c.series.GetSeries(ctx, claimed.CanonicalPath, claimed.ScannerID)
	if err != nil || row == nil {
		b.c.mu.Unlock()
		return err
	}
	if row.DispatchToken != claimed.DispatchToken {
		b.c.mu.Unlock()
		return fmt.Errorf("scanner %s dispatch token changed", claimed.ScannerID)
	}
	now := nowUTC(b.c)
	releaseClaimKeepingPaths(row)
	row.ClearUnavailable()
	row.LastStartedAt = now
	row.ActiveScanID = record.ID
	planner.rearmHeldDesireLocked(row)
	err = planner.storeLocked(ctx, row)
	b.c.mu.Unlock()
	if err != nil {
		return err
	}

	latest, err := b.c.reads.Get(ctx, record.ID)
	if err != nil {
		return err
	}
	if latest != nil && scanbase.StatusTerminal(latest.Status) {
		return planner.settleTerminal(ctx, *latest)
	}
	return nil
}

// Retry changed-file work; release members from a pass that started without them.
func (b claimBook) releaseUndispatched(ctx context.Context, canonical string, row scanbase.SeriesRow, cause error) {
	dispatcher := rootDispatcher(b)
	if fault, ok := scancatalog.AsConfigFault(cause); ok {
		dispatcher.logDispatch(ctx, "unavailable", canonical, []scanbase.SeriesRow{row}, cause, "reason", string(fault.Reason))
		markUnavailableDispatch(ctx, b.c, row, fault)
		return
	}
	if row.DispatchPassID == "" {
		dispatcher.logDispatch(ctx, "requeued", canonical, []scanbase.SeriesRow{row}, cause)
		b.requeueDispatch(ctx, row)
		return
	}
	dispatcher.logDispatch(ctx, "left_pass", canonical, []scanbase.SeriesRow{row}, cause, "pass_id", row.DispatchPassID)
	b.leavePass(ctx, row)
}

// Cleanup must outlive a canceled request but never an unavailable store.
func (b claimBook) cleanupDispatches(ctx context.Context, claimed []scanbase.SeriesRow) {
	if len(claimed) == 0 {
		return
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), dispatchCleanupTimeout)
	defer cancel()
	b.requeueDispatches(cleanup, claimed)
}

func (b claimBook) requeueDispatches(ctx context.Context, rows []scanbase.SeriesRow) {
	for _, row := range rows {
		b.requeueDispatch(ctx, row)
	}
}

func (b claimBook) requeueDispatch(ctx context.Context, claimed scanbase.SeriesRow) {
	b.c.mu.Lock()
	defer b.c.mu.Unlock()
	row, err := b.c.series.GetSeries(ctx, claimed.CanonicalPath, claimed.ScannerID)
	if err != nil {
		slog.WarnContext(ctx, "read scan dispatch for requeue", "scanner_id", claimed.ScannerID, "error", err)
		return
	}
	if row == nil || row.DispatchToken != claimed.DispatchToken {
		return
	}
	now := nowUTC(b.c)
	cfg := cadenceCfg(b.c)
	abandonClaimLocked(row, true)
	armBackoff(row, cfg, now)
	if err := seriesPlanner(b).storeLocked(ctx, row); err != nil {
		slog.WarnContext(ctx, "requeue scan series dispatch", "scanner_id", row.ScannerID, "error", err)
	}
}

// leavePass releases an undispatchable pass member while preserving newer demand.
func (b claimBook) leavePass(ctx context.Context, claimed scanbase.SeriesRow) {
	b.c.mu.Lock()
	defer b.c.mu.Unlock()
	row, err := b.c.series.GetSeries(ctx, claimed.CanonicalPath, claimed.ScannerID)
	if err != nil || row == nil || row.DispatchToken != claimed.DispatchToken {
		return
	}
	abandonClaimLocked(row, false)
	planner := seriesPlanner(b)
	planner.rearmHeldDesireLocked(row)
	if err := planner.storeLocked(ctx, row); err != nil {
		slog.WarnContext(ctx, "release full pass member", "scanner_id", row.ScannerID, "error", err)
	}
}
