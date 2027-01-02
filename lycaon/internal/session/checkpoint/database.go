package checkpoint

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
)

// CaptureReviewed binds delayed writes to their opening prompt without
// advancing the ordinary first-touch ledger or changing the active anchor.
func (c *Capture) CaptureReviewed(ctx context.Context, store *Store, session string, anchors []string, rootID, dir string, paths []string) error {
	stale := errors.New("review checkpoint unavailable or superseded")
	if store == nil || session == "" || rootID == "" || !filepath.IsAbs(dir) || len(anchors) == 0 || len(paths) == 0 {
		return stale
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for n, anchor := range anchors {
		m, err := store.Load(ctx, session, anchor)
		if err != nil || m.SessionID != session || m.AnchorMessageID != anchor || m.Truncated || m.Paths == nil {
			return stale
		}
		for _, path := range paths {
			key := entryKey(rootID, path)
			if NormalizePath(path) != path || path == "" || !filepath.IsLocal(path) || skipCheckpointPath(path) ||
				slices.Contains(m.Skipped, path) || (key != path && slices.Contains(m.Skipped, key)) {
				return stale
			}
			prior, touched := m.Paths[key]
			if !touched && key != path {
				prior, touched = m.Paths[path]
			}
			if touched && (n != 0 || prior.RootID != "" && prior.RootID != rootID) {
				return stale
			}
		}
	}
	// The checkpoint store reads only its primary tree. For another root the
	// root-qualified source journal owns the preimages, never a primary namesake.
	if store.ProjectDir() != filepath.Clean(dir) {
		return nil
	}
	for _, path := range paths {
		if err := store.CapturePreImage(ctx, session, anchors[0], path, rootID); err != nil {
			return err
		}
	}
	m, err := store.Load(ctx, session, anchors[0])
	if err != nil || m.Truncated {
		return stale
	}
	for _, path := range paths {
		key := entryKey(rootID, path)
		if _, ok := m.Paths[key]; !ok {
			if _, legacy := m.Paths[path]; !legacy {
				return stale
			}
		}
	}
	return nil
}
