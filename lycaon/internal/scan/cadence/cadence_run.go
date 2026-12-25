package cadence

import (
	"context"
	"log/slog"
	"sort"
	"sync"
	"time"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/workcount"
)

// The broker bounds IO within each capture; these slots let another root make
// progress while a large root prepares its generation. Pending work stays in SQL.
const cadenceDispatchConcurrency = 2

func (c *Service) Run(ctx context.Context) error {
	if !configured(c) {
		<-ctx.Done()
		return ctx.Err()
	}
	completed := make(chan string, cadenceDispatchConcurrency)
	active := make(map[string]bool)
	tick := workcount.StartPeriodic("scan/cadence.Service.Run", cadenceCfg(c).ReconcileInterval())
	defer tick.Stop()
	ctx = tick.Context(ctx)
	// An idle reconcile reads active and scheduled series.
	tick.DeclareStatements(2)
	var workers sync.WaitGroup
	defer workers.Wait()
	planner := seriesPlanner{c: c}
	dispatcher := rootDispatcher{c: c}
	for ctx.Err() == nil {
		changed := c.Settings.Changed()
		seriesChanged := c.series.Changed.Wake()
		planner.reconcileActive(ctx)
		interval := cadenceCfg(c).ReconcileInterval()
		delay := interval
		if securityOn(c) {
			startable, nextAt := dispatcher.planDispatch(ctx, active)
			for _, root := range startable {
				if len(active) >= cadenceDispatchConcurrency {
					break
				}
				active[root] = true
				workers.Add(1)
				go func() {
					defer workers.Done()
					dispatcher.dispatchRoot(ctx, root)
					completed <- root
				}()
			}
			if !nextAt.IsZero() {
				if remaining := nextAt.Sub(nowUTC(c)); remaining > 0 {
					delay = min(delay, remaining)
				} else {
					delay = min(delay, time.Nanosecond)
				}
			}
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
		case root := <-completed:
			delete(active, root)
		case <-seriesChanged:
		case <-changed:
		case <-timer.C:
			tick.WakeAfter(delay, interval)
		}
		timer.Stop()
	}
	return ctx.Err()
}

func (d rootDispatcher) dueRoots(ctx context.Context) []string {
	startable, _ := d.planDispatch(ctx, nil)
	return startable
}

// planDispatch resumes and reconciles roots, then answers which inactive roots
// can start right now and the earliest time to look again for held-back rows.
func (d rootDispatcher) planDispatch(ctx context.Context, active map[string]bool) ([]string, time.Time) {
	if err := seriesPlanner(d).resume(ctx); err != nil {
		slog.WarnContext(ctx, "resume stored scan work", "error", err)
	}
	reconcileUnavailable(ctx, d.c)
	startable, nextAt := d.evaluateScheduled(ctx, active)
	d.c.mu.Lock()
	resumed := d.c.resumed
	d.c.mu.Unlock()
	if !resumed {
		retryAt := nowUTC(d.c).Add(cadenceCfg(d.c).WriteBurstSettle())
		if nextAt.IsZero() || retryAt.Before(nextAt) {
			nextAt = retryAt
		}
	}
	return startable, nextAt
}

func (d rootDispatcher) evaluateScheduled(ctx context.Context, active map[string]bool) ([]string, time.Time) {
	scheduled, err := d.c.series.ListScheduledSeries(ctx)
	if err != nil {
		slog.WarnContext(ctx, "scan cadence list scheduled", "error", err)
		return nil, nowUTC(d.c).Add(cadenceCfg(d.c).WriteBurstSettle())
	}
	byRoot := make(map[string][]scanbase.SeriesRow)
	roots := make([]string, 0)
	for _, row := range scheduled {
		if _, seen := byRoot[row.CanonicalPath]; !seen {
			roots = append(roots, row.CanonicalPath)
		}
		byRoot[row.CanonicalPath] = append(byRoot[row.CanonicalPath], row)
	}
	sort.Strings(roots)
	now := nowUTC(d.c)
	d.c.mu.Lock()
	defer d.c.mu.Unlock()
	claims := claimBook(d)
	var startable []string
	var nextAt time.Time
	wantAt := func(at time.Time) {
		if at.IsZero() {
			return
		}
		if nextAt.IsZero() || at.Before(nextAt) {
			nextAt = at
		}
	}
	for _, root := range roots {
		if active[root] {
			continue
		}
		plan, err := claims.evaluateRootLocked(ctx, root, byRoot[root], now, false)
		if err != nil {
			slog.WarnContext(ctx, "evaluate scheduled scan root", "path", root, "error", err)
			wantAt(now.Add(cadenceCfg(d.c).WriteBurstSettle()))
			continue
		}
		if len(plan.ready) > 0 {
			startable = append(startable, root)
		}
		wantAt(plan.checkAt)
	}
	return startable, nextAt
}

func (d rootDispatcher) nextWake(ctx context.Context, recovery time.Duration) time.Duration {
	_, nextAt := d.evaluateScheduled(ctx, nil)
	if nextAt.IsZero() {
		return recovery
	}
	remaining := nextAt.Sub(nowUTC(d.c))
	if remaining <= 0 {
		return min(recovery, time.Nanosecond)
	}
	return min(recovery, remaining)
}
