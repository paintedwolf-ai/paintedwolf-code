package checkpoint

import (
	"context"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/scopedstore"
)

// Capture serializes an anchor's manifest and its first-touch interval.
type Capture struct {
	mu              sync.Mutex
	mutations       mutationLedger
	anchors         scopedstore.LRU[string]
	pendingTruncate map[string]map[string]struct{}
}

func (c *Capture) Open(ctx context.Context, store *Store, rootID, anchorID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.flushPendingTruncateLocked(ctx, store, rootID)
	man, err := store.Open(ctx, rootID, anchorID)
	if err != nil {
		return err
	}
	c.mutations.SeedFromManifest(rootID, man)
	c.anchors.Store(rootID, anchorID)
	return nil
}

func (c *Capture) Reset(rootID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.anchors.Delete(rootID)
	c.mutations.Clear(rootID)
	if c.pendingTruncate != nil {
		delete(c.pendingTruncate, rootID)
	}
}

func (c *Capture) isPendingTruncateLocked(rootID, anchor string) bool {
	if c.pendingTruncate == nil {
		return false
	}
	_, ok := c.pendingTruncate[rootID][anchor]
	return ok
}

func (c *Capture) clearPendingTruncateLocked(rootID, anchor string) {
	if c.pendingTruncate == nil {
		return
	}
	anchors := c.pendingTruncate[rootID]
	delete(anchors, anchor)
	if len(anchors) == 0 {
		delete(c.pendingTruncate, rootID)
	}
}

func (c *Capture) flushPendingTruncateLocked(ctx context.Context, store *Store, rootID string) {
	if store == nil || c.pendingTruncate == nil {
		return
	}
	anchors := c.pendingTruncate[rootID]
	for anchor := range anchors {
		if err := store.MarkTruncated(ctx, rootID, anchor); err == nil {
			delete(anchors, anchor)
		}
	}
	if len(anchors) == 0 {
		delete(c.pendingTruncate, rootID)
	}
}

func (c *Capture) markTruncatedLocked(ctx context.Context, store *Store, rootID, anchor string) {
	if err := store.MarkTruncated(ctx, rootID, anchor); err != nil {
		store.PersistTruncatedMarker(rootID, anchor)
		if c.pendingTruncate == nil {
			c.pendingTruncate = make(map[string]map[string]struct{})
		}
		if c.pendingTruncate[rootID] == nil {
			c.pendingTruncate[rootID] = make(map[string]struct{})
		}
		c.pendingTruncate[rootID][anchor] = struct{}{}
		return
	}
	c.clearPendingTruncateLocked(rootID, anchor)
}

func (c *Capture) MarkIncomplete(ctx context.Context, store *Store, rootID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	anchor, _ := c.anchors.Load(rootID)
	if anchor == "" {
		return
	}
	c.markTruncatedLocked(ctx, store, rootID, anchor)
}

func (c *Capture) RecordPath(ctx context.Context, store *Store, rootID, projectRootID, path string) {
	rootDir := ""
	if store != nil {
		rootDir = store.ProjectDir()
	}
	c.RecordPathInDir(ctx, store, rootID, projectRootID, rootDir, path)
}

func (c *Capture) RecordPathInDir(ctx context.Context, store *Store, rootID, projectRootID, rootDir, path string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	anchor, _ := c.anchors.Load(rootID)
	if anchor == "" {
		return
	}
	c.flushPendingTruncateLocked(ctx, store, rootID)
	if c.isPendingTruncateLocked(rootID, anchor) {
		return
	}
	if strings.TrimSpace(projectRootID) != "" && strings.TrimSpace(rootDir) == "" {
		c.markTruncatedLocked(ctx, store, rootID, anchor)
		return
	}
	first, overflowed := c.mutations.RecordPrimaryTouchForRoot(rootID, projectRootID, path)
	if overflowed {
		c.markTruncatedLocked(ctx, store, rootID, anchor)
		return
	}
	if first {
		if err := store.CapturePreImageInDir(ctx, rootID, anchor, path, projectRootID, rootDir); err != nil {
			c.markTruncatedLocked(ctx, store, rootID, anchor)
		}
	}
}

func (c *Capture) RecordBlueprint(ctx context.Context, store *Store, rootID, path string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	anchor, _ := c.anchors.Load(rootID)
	if anchor != "" {
		_ = store.CaptureBlueprintBinding(ctx, rootID, anchor, path)
	}
}

func (c *Capture) DropSession(ctx context.Context, store *Store, sessionID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pendingTruncate != nil {
		delete(c.pendingTruncate, sessionID)
	}
	return store.DropSession(ctx, sessionID)
}

func (c *Capture) DropAnchors(ctx context.Context, store *Store, rootID string, anchors []string) {
	if store == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, anchor := range anchors {
		c.clearPendingTruncateLocked(rootID, anchor)
		_ = store.DropAnchor(ctx, rootID, anchor)
	}
}

// mutationLedger records first touches under Capture.mu, up to MaxPaths per interval.
type mutationLedger struct {
	bySession map[string]map[string]struct{} // sessionID -> primary paths
	// reportedOverflow marks the checkpoint incomplete once per interval.
	reportedOverflow map[string]bool
}

// RecordPrimaryTouch reports whether relPath needs a pre-image.
// overflowed fires once when the checkpoint reaches its path limit.
func (l *mutationLedger) RecordPrimaryTouch(sessionID, relPath string) (first, overflowed bool) {
	return l.RecordPrimaryTouchForRoot(sessionID, "", relPath)
}

// RecordPrimaryTouchForRoot reports whether (projectRootID, relPath) needs a pre-image.
func (l *mutationLedger) RecordPrimaryTouchForRoot(sessionID, projectRootID, relPath string) (first, overflowed bool) {
	if l == nil {
		return false, false
	}
	sessionID = strings.TrimSpace(sessionID)
	key := entryKey(projectRootID, relPath)
	if sessionID == "" || key == "" {
		return false, false
	}
	if l.bySession == nil {
		l.bySession = make(map[string]map[string]struct{})
	}
	if l.reportedOverflow == nil {
		l.reportedOverflow = make(map[string]bool)
	}
	paths := l.bySession[sessionID]
	if paths == nil {
		paths = make(map[string]struct{})
		l.bySession[sessionID] = paths
	}
	if _, dup := paths[key]; dup {
		return false, false
	}
	if len(paths) >= MaxPaths {
		if l.reportedOverflow[sessionID] {
			return false, false
		}
		l.reportedOverflow[sessionID] = true
		return false, true
	}
	paths[key] = struct{}{}
	return true, false
}

// SeedFromManifest resets sessionID's interval and populates it from an existing manifest.
func (l *mutationLedger) SeedFromManifest(sessionID string, man *Manifest) {
	if l == nil {
		return
	}
	l.Clear(sessionID)
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || man == nil {
		return
	}
	if len(man.Paths) == 0 && len(man.Skipped) == 0 && !man.Truncated {
		return
	}
	if l.bySession == nil {
		l.bySession = make(map[string]map[string]struct{})
	}
	if l.reportedOverflow == nil {
		l.reportedOverflow = make(map[string]bool)
	}
	paths := make(map[string]struct{}, len(man.Paths)+len(man.Skipped))
	for key := range man.Paths {
		paths[key] = struct{}{}
	}
	for _, key := range man.Skipped {
		paths[key] = struct{}{}
	}
	l.bySession[sessionID] = paths
	if man.Truncated {
		l.reportedOverflow[sessionID] = true
	}
}

// Clear starts a new capture interval for sessionID.
func (l *mutationLedger) Clear(sessionID string) {
	if l == nil {
		return
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return
	}
	delete(l.bySession, sessionID)
	delete(l.reportedOverflow, sessionID)
}

func NormalizePath(relPath string) string {
	if relPath == "" {
		return ""
	}
	relPath = filepath.ToSlash(filepath.Clean(relPath))
	if relPath == "." || sandbox.HasParentTraversal(relPath) {
		return ""
	}
	return relPath
}
