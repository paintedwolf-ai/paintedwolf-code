package cadence

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/fspath"
)

type rootTracker struct {
	retired    map[string]struct{}
	dispatches map[string]map[string]context.CancelFunc
	// undecided holds the folders whose use is not known, so that each is
	// reported once until it is known again.
	reports   sync.Mutex
	undecided map[string]struct{}
}

func (r *rootTracker) isRetired(canonical string) bool {
	_, ok := r.retired[canonical]
	return ok
}

func (r *rootTracker) attach(canonical string) {
	delete(r.retired, canonical)
}

func (r *rootTracker) retire(canonical string) {
	if r.retired == nil {
		r.retired = make(map[string]struct{})
	}
	r.retired[canonical] = struct{}{}
	r.cancelDispatches(canonical)
}

func (r *rootTracker) cancelDispatches(canonical string) {
	for _, cancel := range r.dispatches[canonical] {
		cancel()
	}
}

func (r *rootTracker) beginDispatch(ctx context.Context, mu *sync.Mutex, canonical, token string) (context.Context, func(), bool) {
	mu.Lock()
	defer mu.Unlock()
	if r.isRetired(canonical) {
		return ctx, nil, false
	}
	ctx, cancel := context.WithCancel(ctx)
	if r.dispatches == nil {
		r.dispatches = make(map[string]map[string]context.CancelFunc)
	}
	if r.dispatches[canonical] == nil {
		r.dispatches[canonical] = make(map[string]context.CancelFunc)
	}
	r.dispatches[canonical][token] = cancel
	return ctx, func() {
		cancel()
		mu.Lock()
		defer mu.Unlock()
		delete(r.dispatches[canonical], token)
		if len(r.dispatches[canonical]) == 0 {
			delete(r.dispatches, canonical)
		}
	}, true
}

// RootAttached admits a new registry attachment before background warming starts.
func (c *Service) RootAttached(root string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.roots.attach(fspath.CanonicalPath(root))
}

// inUse asks InUse and reports a folder once when the answer is not known. A
// folder that moved behind a link is known by its new place only.
func (c *Service) inUse(ctx context.Context, canonical string) (used, known bool) {
	if folder, resolved := fspath.CanonicalPathOrMissing(canonical); resolved && folder != canonical {
		return false, true
	}
	if c.InUse == nil {
		return true, true
	}
	used, err := c.InUse(ctx, canonical)
	c.roots.reports.Lock()
	defer c.roots.reports.Unlock()
	if err == nil {
		delete(c.roots.undecided, canonical)
		return used, true
	}
	if _, reported := c.roots.undecided[canonical]; !reported {
		if c.roots.undecided == nil {
			c.roots.undecided = make(map[string]struct{})
		}
		c.roots.undecided[canonical] = struct{}{}
		slog.WarnContext(ctx, "automatic scans wait: not known whether the folder is still used", "path", canonical, "err", err)
	}
	return false, false
}

// RetireRoot cancels dispatch and forgets demand after the last project detaches.
// Completed scan records remain available independently of automatic scheduling.
func (c *Service) RetireRoot(ctx context.Context, root string) error {
	if c == nil || c.series == nil || strings.TrimSpace(root) == "" {
		return nil
	}
	return c.forgetUnused(ctx, fspath.CanonicalPath(root), c.roots.retire)
}

// ReconcileRoots forgets the stored demand of folders that nobody uses any more:
// one detached while that was not known, one that moved behind a link, and a
// draft whose promotion was interrupted.
func (c *Service) ReconcileRoots(ctx context.Context) error {
	if c == nil || c.series == nil {
		return nil
	}
	paths, err := c.series.ListRoots(ctx)
	if err != nil {
		return err
	}
	for _, path := range paths {
		err = errors.Join(err, c.forgetUnused(ctx, path, c.roots.cancelDispatches))
	}
	return err
}

// forgetUnused deletes the demand of a folder that is known to be unused.
func (c *Service) forgetUnused(ctx context.Context, canonical string, stop func(string)) error {
	// Terminal callbacks take the cadence lock. Cancel exact scan IDs after
	// deleting their series and releasing the lock.
	var active []string
	defer func() {
		for _, id := range active {
			c.Preempt(ctx, id, "folder no longer used")
		}
	}()
	c.mu.Lock()
	defer c.mu.Unlock()
	// Ask under the same lock as RootAttached so a concurrent attachment wins.
	if used, known := c.inUse(ctx, canonical); used || !known {
		return nil
	}
	stop(canonical)
	rows, err := c.series.ListSeriesForPath(ctx, canonical)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err := c.series.DeleteSeries(ctx, canonical, row.ScannerID); err != nil {
			return err
		}
		if row.ActiveScanID != "" && c.Preempt != nil {
			active = append(active, row.ActiveScanID)
		}
	}
	return nil
}
