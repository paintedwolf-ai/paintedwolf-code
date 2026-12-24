package cadence

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/fspath"
)

type rootTracker struct {
	retired    map[string]struct{}
	dispatches map[string]map[string]context.CancelFunc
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

// RetireRoot cancels dispatch and forgets demand after the last project detaches.
// Completed scan records remain available independently of automatic scheduling.
func (c *Service) RetireRoot(ctx context.Context, root string, attached func(context.Context, string) (bool, error)) error {
	if c == nil || c.series == nil || strings.TrimSpace(root) == "" {
		return nil
	}
	return c.retire(ctx, fspath.CanonicalPath(root), attached)
}

// retire forgets the demand stored under canonical unless attached keeps it.
func (c *Service) retire(ctx context.Context, canonical string, attached func(context.Context, string) (bool, error)) error {
	// Terminal callbacks take the cadence lock. Cancel exact scan IDs after
	// deleting their series and releasing the lock.
	var active []string
	defer func() {
		for _, id := range active {
			c.Preempt(ctx, id, "project root detached")
		}
	}()
	c.mu.Lock()
	defer c.mu.Unlock()
	// Check under the same lock as RootAttached so a concurrent attachment wins.
	if attached != nil {
		keep, err := attached(ctx, canonical)
		if err != nil || keep {
			return err
		}
	}
	c.roots.retire(canonical)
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

// ReconcileRoots retires the stored demand of folders that no project has any
// more: one detached while that could not be told, one that moved behind a link
// and is known by its new place, and a draft whose promotion was interrupted.
func (c *Service) ReconcileRoots(ctx context.Context, attached func(context.Context, string) (bool, error)) error {
	if c == nil || c.series == nil {
		return nil
	}
	paths, err := c.series.ListRoots(ctx)
	if err != nil {
		return err
	}
	for _, path := range paths {
		if folder, resolved := fspath.CanonicalPathOrMissing(path); resolved && folder != path {
			err = errors.Join(err, c.retire(ctx, path, nil))
			continue
		}
		err = errors.Join(err, c.retire(ctx, path, attached))
	}
	return err
}
