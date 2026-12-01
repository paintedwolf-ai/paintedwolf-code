package sourcecatalog

import (
	"context"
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
	if c.fenced == nil {
		c.fenced = make(map[rootBinding]int)
	}
	for key := range keys {
		c.fenced[key]++
	}
	var err error
	for key := range keys {
		if err = c.retireRootStores(ctx, key.project, key.path); err != nil {
			break
		}
	}
	c.treeLifecycle.Unlock()
	release := sync.OnceFunc(func() {
		c.treeLifecycle.Lock()
		defer c.treeLifecycle.Unlock()
		c.mu.Lock()
		defer c.mu.Unlock()
		for treeKey, store := range c.trees {
			core := store.core()
			if keys[rootBinding{core.projectID, filepath.Clean(core.root.Path)}] && core.retired {
				delete(c.trees, treeKey)
			}
		}
		for key := range keys {
			c.fenced[key]--
			if c.fenced[key] == 0 {
				delete(c.fenced, key)
			}
		}
	})
	if err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// ReleaseUnattachedRoot rechecks durable ownership while new stores and
// publications on a successor store cannot enter the lifecycle lookup.
func (c *TreeStores) ReleaseUnattachedRoot(ctx context.Context, path string, attached func(context.Context, string) (bool, error)) error {
	c.treeLifecycle.Lock()
	defer c.treeLifecycle.Unlock()
	live, err := attached(ctx, path)
	if err != nil || live {
		return err
	}
	return c.retireRootStores(ctx, "", filepath.Clean(path))
}
