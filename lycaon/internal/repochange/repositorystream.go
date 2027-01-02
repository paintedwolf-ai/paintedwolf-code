package repochange

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"os"

	"github.com/fsnotify/fsnotify"
	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/observability"
)

func (r *repositoryRefs) openStream(ctx context.Context) {
	stream, err := r.watches.open(r.surfaces.commonDir)
	r.mu.Lock()
	r.lost = err != nil
	previous := r.releaseLocked()
	var stop chan struct{}
	var drains chan chan struct{}
	if err == nil && !r.closed {
		stop, drains = make(chan struct{}), make(chan chan struct{})
		r.stream, r.stop, r.drains = stream, stop, drains
		stream = nil
	}
	current := r.stream
	r.mu.Unlock()
	for _, unused := range []PlatformWatcher{previous, stream} {
		if unused != nil {
			_ = unused.Close()
		}
	}
	if stop == nil {
		return
	}
	loopCtx, finish, err := r.watches.work.Begin(context.WithoutCancel(ctx))
	if err != nil {
		r.mu.Lock()
		r.lost = true
		r.mu.Unlock()
		return
	}
	go func() {
		defer finish()
		r.loop(loopCtx, current, stop, drains)
	}()
}

// releaseLocked detaches the stream and returns what it cost.
func (r *repositoryRefs) releaseLocked() PlatformWatcher {
	stream := r.stream
	if r.stop != nil {
		close(r.stop)
	}
	r.stream, r.stop, r.drains = nil, nil, nil
	for _, cost := range r.folders {
		r.watches.budget.Give(cost)
	}
	clear(r.folders)
	clear(r.refused)
	return stream
}

func (r *repositoryRefs) loop(ctx context.Context, stream PlatformWatcher, stop <-chan struct{}, drains <-chan chan struct{}) {
	for {
		select {
		case <-stop:
			return
		case drained := <-drains:
			open := r.drain(ctx, stream)
			// A stream that replaces another one runs before the repository was
			// compared.
			r.ops.Lock()
			close(drained)
			r.ops.Unlock()
			if !open {
				return
			}
		case ev, ok := <-stream.EventChannel():
			if !ok {
				return
			}
			r.observe(ctx, ev)
		case err, ok := <-stream.ErrorChannel():
			if !ok {
				return
			}
			r.failed(ctx, err)
		case _, ok := <-stream.ResyncChannel():
			if !ok {
				return
			}
			r.compareAll(ctx)
		}
	}
}

// drain handles what the stream already delivered and reports whether it is
// still open.
func (r *repositoryRefs) drain(ctx context.Context, stream PlatformWatcher) bool {
	for {
		select {
		case ev, ok := <-stream.EventChannel():
			if !ok {
				return false
			}
			r.observe(ctx, ev)
		case err, ok := <-stream.ErrorChannel():
			if !ok {
				return false
			}
			r.failed(ctx, err)
		case _, ok := <-stream.ResyncChannel():
			if !ok {
				return false
			}
			r.compareAll(ctx)
		default:
			return true
		}
	}
}

func (r *repositoryRefs) failed(ctx context.Context, err error) {
	if !errors.Is(err, fsnotify.ErrEventOverflow) {
		r.mu.Lock()
		r.lost = true
		r.mu.Unlock()
	}
	r.compareAll(ctx)
}

// settle returns once every change made before the call was compared. The
// root's own barrier already ordered the kernel stream that all watches of a
// nonrecursive platform share.
func (r *repositoryRefs) settle(ctx context.Context) {
	for {
		r.mu.Lock()
		stream, stop, drains := r.stream, r.stop, r.drains
		r.mu.Unlock()
		if stream == nil {
			return
		}
		if flusher, ok := stream.(flushingPlatformWatcher); ok && r.watches.recursive {
			flusher.Flush(ctx)
		}
		drained := make(chan struct{})
		select {
		case drains <- drained:
			select {
			case <-drained:
			case <-ctx.Done():
			}
			return
		case <-stop:
			// The stream that replaced this one answers.
		case <-ctx.Done():
			return
		}
	}
}

// followOwn registers a checkout's Git folder; its log folders are registered
// when compareOwn lists them. A Git folder that is registered already stays as
// it is: a new registration would swallow the notice that the folder was replaced.
func (r *repositoryRefs) followOwn(reader *refObserver) {
	if !r.follows(reader.surfaces.gitDir) {
		r.follow(reader.surfaces.gitDir)
	}
}

func (r *repositoryRefs) follows(folder string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, held := r.folders[folder]
	return held
}

// follow registers one folder, again if it is registered already, so the caller
// lists the folder next. One that exists and gets no watch is refused: its files
// are compared at the next read of Git state.
func (r *repositoryRefs) follow(folder string) {
	// Recursive streams already cover the shared tree. A checkout can
	// keep its own Git directory outside that tree.
	if r.watches.recursive && pathWithin(r.surfaces.commonDir, folder) {
		return
	}
	cost, affordable := folderCost(folder)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stream == nil {
		return
	}
	previous, held := r.folders[folder]
	if held {
		cost = previous
	} else {
		affordable = affordable && len(r.folders) < r.watches.maxDirs && r.watches.budget.Take(cost)
	}
	if affordable && r.stream.Add(folder) == nil {
		r.folders[folder] = cost
		delete(r.refused, folder)
		return
	}
	if held || affordable {
		r.watches.budget.Give(cost)
	}
	delete(r.folders, folder)
	switch {
	case isFolder(folder):
		r.refused[folder] = struct{}{}
	case folder == r.surfaces.commonDir:
		// Nothing would tell that it came back.
		r.lost = true
	}
}

func folderCost(folder string) (int, bool) {
	if !descriptors.WatchEntryDescriptors {
		return descriptors.DirectoryCost(0), true
	}
	entries, err := os.ReadDir(folder)
	if err != nil {
		return 0, false
	}
	cost := descriptors.DirectoryCost(len(entries))
	return cost, cost <= descriptors.DirectoryCostCeiling()
}

// reprice follows the width of a folder where each entry costs a descriptor.
func (r *repositoryRefs) reprice(folder string) {
	cost, affordable := folderCost(folder)
	r.mu.Lock()
	defer r.mu.Unlock()
	previous, held := r.folders[folder]
	if !held {
		return
	}
	if affordable && (cost <= previous || r.watches.budget.Take(cost-previous)) {
		r.watches.budget.Give(previous - cost)
		r.folders[folder] = cost
		return
	}
	r.releaseFolderLocked(folder, previous)
	r.refused[folder] = struct{}{}
}

// forget returns the watches of a folder that is gone and of all below it.
func (r *repositoryRefs) forget(path string) {
	r.mu.Lock()
	_, held := r.folders[path]
	_, refused := r.refused[path]
	r.mu.Unlock()
	if held || refused {
		r.releaseFolders(func(folder string) bool { return pathWithin(path, folder) })
	}
}

func (r *repositoryRefs) releaseFolders(release func(string) bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for folder, cost := range r.folders {
		if release(folder) {
			r.releaseFolderLocked(folder, cost)
		}
	}
	maps.DeleteFunc(r.refused, func(folder string, _ struct{}) bool { return release(folder) })
}

func (r *repositoryRefs) releaseFolderLocked(folder string, cost int) {
	if r.stream != nil {
		_ = r.stream.Remove(folder)
	}
	delete(r.folders, folder)
	r.watches.budget.Give(cost)
}

// dropGoneFolders releases registrations for folders under root that are
// confirmed gone, before new folders are taken. Folders that cannot be read
// stay registered.
func (r *repositoryRefs) dropGoneFolders(root string) {
	r.releaseFolders(func(folder string) bool { return pathWithin(root, folder) && !isFolder(folder) })
}

func (r *repositoryRefs) dropGoneRefusals() {
	r.mu.Lock()
	defer r.mu.Unlock()
	maps.DeleteFunc(r.refused, func(folder string, _ struct{}) bool { return !isFolder(folder) })
}

func (r *repositoryRefs) complete() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.lost && !r.unread && len(r.refused) == 0
}

// report logs the first time part of the repository is not followed.
func (r *repositoryRefs) report() {
	r.mu.Lock()
	incomplete := r.lost || r.unread || len(r.refused) > 0
	warn := incomplete && !r.reported
	r.reported = incomplete
	refused, unread, lost := len(r.refused), r.unread, r.lost
	r.mu.Unlock()
	if warn {
		slog.Warn("part of a repository is not watched or could not be read; it is compared when Git state is read",
			"repository_hash", observability.OpaqueRootHash(r.surfaces.commonDir), "unwatched_dirs", refused, "unread", unread, "stream_lost", lost)
	}
}
