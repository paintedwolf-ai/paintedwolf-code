package repochange

import (
	"context"
	"errors"
	"log/slog"
	"syscall"

	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/observability"
)

// openingWatch is one root's watch while the platform opens it. Its fence tells
// it that the root was closed meanwhile.
type openingWatch struct {
	fence *watchFence
	// done closes once the watch is registered with its opening cut, or given up.
	done chan struct{}
}

func (o *openingWatch) wait(ctx context.Context) error {
	if o == nil {
		return nil
	}
	select {
	case <-o.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// joinWatchLocked releases r.mu and waits until the watch that key has or is
// opening holds its opening cut.
func (r *watcherRegistry) joinWatchLocked(ctx context.Context, key string) error {
	opening, existing := r.openings[key], r.byDir[key]
	r.mu.Unlock()
	if err := opening.wait(ctx); err != nil {
		return err
	}
	existing.waitOpeningReservation(ctx)
	return ctx.Err()
}

// openLocked starts to open the watch of key in place of lost. The opening is
// registry work of its own: it outlives the caller that asked for it.
func (r *watcherRegistry) openLocked(ctx context.Context, key string, lost *worktreeWatcher) *openingWatch {
	loopCtx, finish, err := r.work.Begin(context.WithoutCancel(ctx))
	if err != nil {
		return nil
	}
	if r.repositories == nil {
		r.repositories = newRepositoryWatches(r.maxDirs, r.budget, &r.work)
	}
	if r.debounce == nil {
		r.debounce = newDebouncer(DefaultDebounce)
	}
	if r.openings == nil {
		r.openings = map[string]*openingWatch{}
	}
	delete(r.byDir, key)
	opening := &openingWatch{fence: r.addFenceLocked(key), done: make(chan struct{})}
	r.openings[key] = opening
	go func() {
		defer finish()
		r.open(loopCtx, key, opening, lost)
	}()
	return opening
}

// open opens the watch of key, registers it, and runs its loop until it closes.
// When it cannot start, the next caller tries again.
func (r *watcherRegistry) open(ctx context.Context, key string, opening *openingWatch, lost *worktreeWatcher) {
	if lost != nil {
		lost.close()
	}
	w, err := newWorktreeWatcher(key, r.maxDirs, r.budget, r.repositories)
	if err != nil {
		if !errors.Is(err, descriptors.ErrCapacity) && !errors.Is(err, syscall.ENOSPC) {
			slog.WarnContext(ctx, "worktree watch could not start", "root_hash", observability.OpaqueRootHash(key), "error_class", watchErrorClass(err))
		}
	}
	if !r.register(ctx, key, opening, w) {
		if w != nil {
			w.close()
		}
		close(opening.done)
		return
	}
	// Observers ask the registry about the watch, and callers may hold locks that
	// observers take, so what joining found is delivered after they are let go.
	changes := w.refs.follow(ctx)
	initial := w.reserveOpening(ctx)
	close(opening.done)
	coverage := w.coverage()
	slog.InfoContext(ctx, "worktree watch bound",
		"root_hash", observability.OpaqueRootHash(key), "recursive", coverage.Recursive, "complete", coverage.Complete)
	deliver(ctx, changes)
	if initial != nil {
		w.loop(ctx, initial)
	}
}

// register ends the opening and reports whether w is now the watch of key. It is
// not when nothing opened, or when key or the registry closed meanwhile.
func (r *watcherRegistry) register(ctx context.Context, key string, opening *openingWatch, w *worktreeWatcher) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.removeFenceLocked(key, opening.fence)
	if r.openings[key] == opening {
		delete(r.openings, key)
	}
	if w == nil || r.closed || opening.fence.retired {
		return false
	}
	w.startup.begin()
	r.incarnationSeq++
	w.incarnation = r.incarnationSeq
	w.debounce = r.debounce
	w.loopContext = ctx
	r.byDir[key] = w
	return true
}

// reserveOpening takes the exact epoch of the opening resync, so that no caller
// samples a later one or takes a cut before it. It returns the end of the
// resync's delivery, nil when there is none.
func (w *worktreeWatcher) reserveOpening(ctx context.Context) <-chan struct{} {
	initial, reserved := w.debounce.NotifyOpeningResync(ctx, w.root, w.incarnation)
	w.mu.Lock()
	if !w.closed && reserved.Value != 0 {
		w.opened = reserved
	} else if !w.closed {
		w.faulted = true
	}
	openingReady := w.startup.finishOpening()
	var ready chan struct{}
	if initial == nil {
		ready = w.startup.finish()
	}
	w.mu.Unlock()
	if openingReady != nil {
		close(openingReady)
	}
	if ready != nil {
		close(ready)
	}
	return initial
}
