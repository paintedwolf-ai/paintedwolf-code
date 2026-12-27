package sourcecatalog

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
)

type rootBinding struct{ project, path string }

// FenceBindings prevents new stores for the departing project and retires
// admitted generations before a potentially long dependent drain. Other
// projects' stores and the shared disk checkpoint remain usable.
func (c *TreeStores) FenceBindings(ctx context.Context, project string, paths []string) (func(), error) {
	keys := make(map[rootBinding]bool)
	for _, path := range paths {
		if project != "" && path != "" {
			keys[rootBinding{project, filepath.Clean(path)}] = true
		}
	}
	c.treeLifecycle.Lock()
	c.fencedMu.Lock()
	if c.fenced == nil {
		c.fenced = make(map[rootBinding]int)
	}
	for key := range keys {
		c.fenced[key]++
	}
	c.fencedMu.Unlock()
	var drains []rootRetirement
	for key := range keys {
		drains = append(drains, c.beginRootRetirement(key.project, key.path, false, true, false))
	}
	c.treeLifecycle.Unlock()
	release := sync.OnceFunc(func() {
		c.treeLifecycle.Lock()
		defer c.treeLifecycle.Unlock()
		c.mu.Lock()
		for treeKey, store := range c.trees {
			core := store.core()
			if keys[rootBinding{core.projectID, filepath.Clean(core.root.Path)}] && core.retired {
				delete(c.trees, treeKey)
			}
		}
		c.mu.Unlock()
		for key := range keys {
			c.declManager().ForgetRetired(key.project, key.path)
		}
		c.fencedMu.Lock()
		for key := range keys {
			c.fenced[key]--
			if c.fenced[key] == 0 {
				delete(c.fenced, key)
			}
		}
		c.fencedMu.Unlock()
	})
	var err error
	for _, drain := range drains {
		err = errors.Join(err, drain.finish(ctx))
	}
	if err != nil {
		release()
		return nil, err
	}
	return release, nil
}
