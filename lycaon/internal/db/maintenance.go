package db

import (
	"context"
	"errors"
	"log/slog"
	"time"
)

// A long drain reports its progress rather than only its end.
const maintenanceLogPasses = 256

// RunMaintenance drains cleanup work in bounded passes after each wake.
func RunMaintenance(ctx context.Context, sqlDB *Store, cfg RetentionConfig) error {
	if sqlDB == nil || !cfg.Enabled {
		return nil
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-sqlDB.maintenanceSignals():
		}
		sqlDB.maintenanceState.add(func(c *maintenanceCounters) { c.wakes++ })
		if err := drainMaintenance(ctx, sqlDB, cfg, waitForMaintenanceTurn); err != nil {
			return err
		}
	}
}

// drainMaintenance completes one wake's bounded passes without needing another
// write. Writes arriving meanwhile make row retention due again, once per signal.
func drainMaintenance(ctx context.Context, sqlDB *Store, cfg RetentionConfig, turn func(context.Context, *Store) error) (err error) {
	var drained drainTotals
	passes := int64(0)
	defer func() {
		releaseCtx := context.WithoutCancel(ctx)
		err = errors.Join(err, sqlDB.releaseVacuumCache(releaseCtx))
		if passes > 0 {
			sqlDB.logMaintenance(releaseCtx, cfg, drained)
		}
	}()
	sqlDB.maintenanceState.add(func(c *maintenanceCounters) { c.drains++ })
	rowsDue := true
	for {
		turnStart := time.Now()
		if err := turn(ctx, sqlDB); err != nil {
			return err
		}
		passStart := time.Now()
		report, err := RunMaintenancePass(ctx, sqlDB, cfg, rowsDue)
		passDone := time.Now()
		sqlDB.maintenanceState.notePass(report, rowsDue, passStart.Sub(turnStart), passDone.Sub(passStart))
		passes++
		drained.pagesReclaimed += report.Vacuum.PagesReclaimed
		drained.rowsDeleted += report.TotalDeleted()
		if err != nil {
			return err
		}
		if passes%maintenanceLogPasses == 0 {
			sqlDB.logMaintenance(ctx, cfg, drained)
		}
		if report.IncrementalVacuumed {
			result, err := CheckpointWAL(ctx, sqlDB)
			if err != nil {
				return err
			}
			sqlDB.maintenanceState.noteCheckpoint(result, time.Since(passDone))
		}
		if report.TotalDeleted() == 0 && !report.IncrementalVacuumed {
			sqlDB.maintenanceState.add(func(c *maintenanceCounters) { c.drainsDone++ })
			return nil
		}
		if report.TotalDeleted() > 0 {
			slog.InfoContext(ctx, "store maintenance batch complete", "deleted", report.TotalDeleted())
		}
		rowsDue = report.TotalDeleted() > 0
		select {
		case <-sqlDB.maintenanceSignals():
			sqlDB.maintenanceState.add(func(c *maintenanceCounters) { c.wakes++ })
			rowsDue = true
		default:
		}
	}
}

// AdmitMaintenance paces maintenance owned outside this package behind
// foreground writes. Other handles have no shared writer to yield to.
func AdmitMaintenance(ctx context.Context, database Handle) error {
	store, ok := database.(*Store)
	if !ok {
		return ctx.Err()
	}
	return waitForMaintenanceTurn(ctx, store)
}

// This is pacing, not an operation deadline: unfinished cleanup retains its
// wake. Each write restarts the quiet period, so the wait wakes on write
// activity and on its own timers, never to re-check. Busy writers defer a turn
// for a bounded time; a turn that starts while a transaction is open queues
// for the single writer connection behind it.
func waitForMaintenanceTurn(ctx context.Context, store *Store) error {
	store.writes.watch()
	defer store.writes.unwatch()
	quiet := time.NewTimer(maintenanceQuietPeriod)
	defer quiet.Stop()
	yield := time.NewTimer(maintenanceTurnMaxYield)
	defer yield.Stop()
	deferrals := int64(0)
	for {
		began := store.writes.next()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-began:
			deferrals++
			quiet.Reset(maintenanceQuietPeriod)
		case <-quiet.C:
			store.maintenanceState.noteTurn(deferrals, false)
			return nil
		case <-yield.C:
			store.maintenanceState.noteTurn(deferrals, true)
			return nil
		}
	}
}
