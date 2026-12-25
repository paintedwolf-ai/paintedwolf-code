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

// Claim all full-pass members together so they read one generation.
func (b claimBook) claimDueSeries(ctx context.Context, canonical string) ([]scanbase.SeriesRow, error) {
	b.c.mu.Lock()
	defer b.c.mu.Unlock()
	if b.c.roots.isRetired(canonical) {
		return nil, nil
	}
	if refused, err := seriesPlanner(b).retireRefusedLocked(ctx, canonical); err != nil || refused {
		return nil, err
	}
	rows, err := b.c.series.ListSeriesForPath(ctx, canonical)
	if err != nil {
		return nil, err
	}
	selection := scanbase.SelectedScanners(ctx, b.c.Registry, canonical)
	open, err := b.c.reads.OpenScansForPath(ctx, canonical)
	if err != nil {
		return nil, err
	}
	openByScanner := make(map[string]api.CodeScan, len(open))
	for _, scan := range open {
		if scan.ScannerID != "" {
			openByScanner[scan.ScannerID] = scan
		}
	}
	now := nowUTC(b.c)
	planner := seriesPlanner(b)
	candidates := make([]*scanbase.SeriesRow, 0, len(rows))
	owed := make(map[string]int)
	free := make(map[string]int)
	for i := range rows {
		row := &rows[i]
		switch selection.State(row.ScannerID) {
		case scanbase.ScannerNotSelected:
			if err := planner.retireLocked(ctx, *row); err != nil {
				return nil, err
			}
			continue
		case scanbase.SelectionNotKnown:
			// Its full pass waits for it.
			if row.DesiredPassID != "" {
				owed[row.DesiredPassID]++
			}
			continue
		case scanbase.ScannerSelected:
		}
		if _, err := refreshAvailabilityLocked(ctx, b.c, row); err != nil {
			return nil, err
		}
		if row.Unavailable() {
			continue
		}
		if row.DispatchToken != "" && now.Sub(row.ClaimHeartbeatAt) >= scanbase.DispatchClaimTTL {
			if err := b.recoverClaim(ctx, row, now); err != nil {
				return nil, err
			}
		}
		if row.DesiredPassID != "" {
			owed[row.DesiredPassID]++
		}
		if row.DispatchToken != "" || row.DueAt.IsZero() || row.DueAt.After(now) {
			continue
		}
		if active, found := openByScanner[row.ScannerID]; found {
			if row.ActiveScanID == "" && scanbase.ProactiveTrigger(active.Trigger) {
				if err := planner.storeLocked(ctx, func(row *scanbase.SeriesRow) bool {
					row.ActiveScanID = active.ID
					return true
				}, row); err != nil {
					return nil, err
				}
			}
			continue
		}
		if row.DesiredPassID != "" {
			free[row.DesiredPassID]++
		}
		candidates = append(candidates, row)
	}
	claimed := make([]scanbase.SeriesRow, 0, len(candidates))
	for _, row := range candidates {
		if row.DesiredPassID != "" && free[row.DesiredPassID] < owed[row.DesiredPassID] {
			continue
		}
		if err := planner.storeLocked(ctx, func(row *scanbase.SeriesRow) bool {
			row.DispatchToken = uuid.NewString()
			row.ClaimHeartbeatAt = now
			row.DispatchPassID = row.DesiredPassID
			row.DispatchPaths = append([]string(nil), row.DesiredPaths...)
			row.DispatchTrigger = row.DesiredTrigger
			row.DesiredPassID = ""
			row.DesiredPaths = nil
			row.DesiredTrigger = ""
			row.DirtySinceAt = time.Time{}
			row.DueAt = time.Time{}
			row.MaxDueAt = time.Time{}
			return true
		}, row); err != nil {
			return claimed, err
		}
		claimed = append(claimed, *row)
	}
	return claimed, nil
}

// recoverClaim returns the work of a claim without a heartbeat to its series.
func (b claimBook) recoverClaim(ctx context.Context, row *scanbase.SeriesRow, now time.Time) error {
	var lastHeartbeat time.Time
	recovered := false
	if err := seriesPlanner(b).storeLocked(ctx, func(row *scanbase.SeriesRow) bool {
		lastHeartbeat = row.ClaimHeartbeatAt
		recovered = row.DispatchToken != "" && now.Sub(lastHeartbeat) >= scanbase.DispatchClaimTTL
		if recovered {
			restoreFrozenDispatch(row, now)
		}
		return recovered
	}, row); err != nil {
		return err
	}
	if recovered {
		slog.WarnContext(ctx, "scan dispatch claim recovered", "component", "scan_cadence",
			"path", row.CanonicalPath, "scanner_id", row.ScannerID, "last_heartbeat_at", lastHeartbeat)
	}
	return nil
}

// settleClaim changes a series while claimed still holds it. It reports false
// when another claim does.
func (b claimBook) settleClaim(ctx context.Context, claimed scanbase.SeriesRow, settle func(*scanbase.SeriesRow)) (bool, error) {
	held := true
	err := seriesPlanner(b).storeLocked(ctx, func(row *scanbase.SeriesRow) bool {
		held = row.DispatchToken == claimed.DispatchToken
		if held {
			settle(row)
		}
		return held
	}, &claimed)
	return held, err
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

func releaseClaim(row *scanbase.SeriesRow) {
	if row.KeepsPaths() {
		row.DesiredPaths = unionSorted(row.DesiredPaths, row.DispatchPaths)
	}
	row.DispatchToken = ""
	row.ClaimHeartbeatAt = time.Time{}
	row.DispatchPassID = ""
	row.DispatchPaths = nil
	row.DispatchTrigger = ""
}

// leaveDispatch releases a claim without a scan. The paths kept for the scanner
// are asked for again.
func leaveDispatch(row *scanbase.SeriesRow) {
	releaseClaim(row)
	if len(row.DesiredPaths) > 0 {
		row.DesiredTrigger = strongerTrigger(row.DesiredTrigger, api.ScanTriggerWriteBurst)
	}
}

// holdDispatchedDesire restores released claim work unless superseded by a newer pass.
func holdDispatchedDesire(row *scanbase.SeriesRow) {
	if row.DesiredPassID == "" {
		row.DesiredPassID = row.DispatchPassID
	}
	if row.DesiredPassID == "" {
		row.DesiredPaths = unionSorted(row.DesiredPaths, row.DispatchPaths)
	}
	row.DesiredTrigger = strongerTrigger(row.DesiredTrigger, row.DispatchTrigger)
}

// restoreFrozenDispatch returns an expired claim to pending work, due immediately.
func restoreFrozenDispatch(row *scanbase.SeriesRow, now time.Time) {
	holdDispatchedDesire(row)
	releaseClaim(row)
	if row.DirtySinceAt.IsZero() {
		row.DirtySinceAt = now
	}
	row.DueAt = now
}

func (b claimBook) finishDispatch(ctx context.Context, claimed scanbase.SeriesRow, record *api.CodeScan, withoutBase bool) error {
	if record == nil {
		return fmt.Errorf("scanner %s enqueue returned no scan", claimed.ScannerID)
	}
	planner := seriesPlanner(b)
	b.c.mu.Lock()
	held, err := b.settleClaim(ctx, claimed, func(row *scanbase.SeriesRow) {
		if withoutBase {
			row.LastCoveredSnapshotID = ""
		}
		releaseClaim(row)
		row.ConsecutiveFailures = 0
		row.ClearUnavailable()
		row.LastStartedAt = nowUTC(b.c)
		row.ActiveScanID = record.ID
		planner.rearmHeldDesireLocked(row)
	})
	b.c.mu.Unlock()
	if err != nil {
		return err
	}
	if !held {
		return fmt.Errorf("scanner %s dispatch token changed", claimed.ScannerID)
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
	now := nowUTC(b.c)
	cfg := cadenceCfg(b.c)
	if _, err := b.settleClaim(ctx, claimed, func(row *scanbase.SeriesRow) {
		holdDispatchedDesire(row)
		releaseClaim(row)
		row.ConsecutiveFailures++
		delay := dispatchBackoff(cfg, row.ConsecutiveFailures)
		if row.DirtySinceAt.IsZero() {
			row.DirtySinceAt = now
		}
		row.DueAt = now.Add(delay)
		row.MaxDueAt = maxTime(row.DirtySinceAt.Add(cfg.MaxDefer()), row.DueAt)
	}); err != nil {
		slog.WarnContext(ctx, "requeue scan series dispatch", "scanner_id", claimed.ScannerID, "error", err)
	}
}

// leavePass releases an undispatchable pass member while preserving newer demand.
func (b claimBook) leavePass(ctx context.Context, claimed scanbase.SeriesRow) {
	b.c.mu.Lock()
	defer b.c.mu.Unlock()
	planner := seriesPlanner(b)
	if _, err := b.settleClaim(ctx, claimed, func(row *scanbase.SeriesRow) {
		leaveDispatch(row)
		planner.rearmHeldDesireLocked(row)
	}); err != nil {
		slog.WarnContext(ctx, "release full pass member", "scanner_id", claimed.ScannerID, "error", err)
	}
}
