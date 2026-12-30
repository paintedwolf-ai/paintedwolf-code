package sourcefeed

import (
	"context"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/workscope"
	"log/slog"
	"strings"
)

// EnsureProjectWatch preserves unchanged bindings and their pending changes.
// A true result identifies a new binding that needs inventory catch-up.
func EnsureProjectWatch(ctx context.Context, lifetime *WatchLifetime, projectID, scopeID string, roots []RootSpec, external ExternalObserver) bool {
	if lifetime != nil {
		activeCtx, finish, err := lifetime.work.Begin(ctx)
		if err != nil {
			return false
		}
		defer finish()
		ctx = activeCtx
	}
	projectID = strings.TrimSpace(projectID)
	cleaned := cleanWatchRoots(roots)
	if projectID == "" || len(cleaned) == 0 {
		return false
	}
	watchRegMu.Lock()
	// A canceled caller, such as a host that is shutting down, binds nothing:
	// its observer would outlive the host that releases the watches it bound.
	// The check holds the registry lock, so it orders against StopProjectWatch.
	if ctx.Err() != nil {
		watchRegMu.Unlock()
		return false
	}
	key := watchKey{projectID, scopeID}
	if lifetime != nil {
		external = lifetime.observer(key, external)
	}
	previous := watchers[key]
	if previous != nil && sameWatchRoots(previous.roots, cleaned) {
		previous.external = external
		previous.lifetime = lifetime
		if lifetime != nil {
			previous.changes.setAdmitCounter(&lifetime.batchEpoch)
		} else {
			previous.changes.setAdmitCounter(nil)
		}
		for _, root := range cleaned {
			repochange.EnsureRoot(ctx, root.Path)
		}
		watchRegMu.Unlock()
		return false
	}
	callbacks := &workscope.Group{}
	if previous != nil {
		// Root replacement keeps active callbacks inside the project's drain.
		callbacks = previous.callbacks
	}
	w := &projectWatch{callbacks: callbacks, projectID: projectID, roots: cleaned, external: external, lifetime: lifetime}
	w.changes = newChangeConverger(externalChangeQuietWindow, externalChangeMaxDelay, w.flushExternalChanges)
	if lifetime != nil {
		w.changes.setAdmitCounter(&lifetime.batchEpoch)
	}
	w.changes.holdWhile(w.gitBusy, externalChangeHoldCeiling)
	// Register the replacement observer before unbinding the previous one so
	// no change falls between them, then transfer any waiting batch without
	// invoking an observer under the caller's locks.
	w.unbind = repochange.RegisterObserver(w.observe)
	if previous != nil {
		previous.unbind()
		if previous.lifetime != nil {
			previous.lifetime.trackRetiring(previous.changes)
		}
		pending, first := previous.changes.closeWithoutFlush()
		w.changes.absorb(ctx, remapPendingBatch(pending, cleaned), first)
	}
	watchers[key] = w
	unusedRoots := unusedWatchRootsLocked(previous)
	for _, root := range unusedRoots {
		repochange.CloseRoot(root)
	}
	for _, root := range cleaned {
		repochange.EnsureRoot(ctx, root.Path)
	}
	watchRegMu.Unlock()
	paths := make([]string, 0, len(cleaned))
	for _, root := range cleaned {
		paths = append(paths, root.Path)
	}
	slog.InfoContext(ctx, "project source watch bound", "project_id", projectID, "roots", paths)
	return true
}

func remapPendingBatch(batch pendingExternalBatch, roots []RootSpec) pendingExternalBatch {
	out := pendingExternalBatch{resync: batch.resync, headMoved: batch.headMoved}
	if out.resync || len(batch.changes) == 0 {
		return out
	}
	for _, change := range batch.changes {
		if kept, ok := rootForPath(roots, change.root.Path); ok {
			out.changes = append(out.changes, pendingExternalChange{root: kept, rel: change.rel})
		}
	}
	return out
}
