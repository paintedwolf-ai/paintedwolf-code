package repochange

import (
	"cmp"
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/observability"
)

// folderRegistration tracks folders that may hold a subfolder without a watch.
// inotify watches one folder at a time, so a subfolder made before its parent
// had a watch sends no event. Reading the parent after its watch began finds it.
// The watcher's mu guards unread, refused, running, and queued.
type folderRegistration struct {
	// registering lets one registration pass run at a time.
	registering sync.Mutex
	// unread folders keep the event loop starting passes.
	unread map[string]struct{}
	// refused folders lacked capacity or permission. The next pass retries them,
	// but they start none.
	refused map[string]struct{}
	// running holds from the first new folder of a pass until its opening is
	// reserved.
	running bool
	queued  bool
	// interrupted tells the event loop that a caller's pass left folders unread.
	interrupted chan struct{}
}

func (w *worktreeWatcher) markUnreadLocked(path string) {
	if w.recursive {
		return
	}
	if w.folders.unread == nil {
		w.folders.unread = map[string]struct{}{}
	}
	w.folders.unread[path] = struct{}{}
}

func (w *worktreeWatcher) markUnread(path string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, watched := w.watched[path]; watched {
		w.markUnreadLocked(path)
	}
}

// markAllUnreadLocked follows lost events: any watched folder may have gained a
// subfolder unnoticed.
func (w *worktreeWatcher) markAllUnreadLocked() {
	for path := range w.watched {
		if w.consumersOfLocked(path)&watchConsumerCatalog != 0 {
			w.markUnreadLocked(path)
		}
	}
}

func (w *worktreeWatcher) unregisteredLocked() bool {
	return w.folders.running || len(w.folders.unread) > 0 || len(w.folders.refused) > 0
}

// registerUnread starts a pass for unread folders without holding up the event
// loop.
func (w *worktreeWatcher) registerUnread(ctx context.Context, passes *sync.WaitGroup) {
	w.mu.Lock()
	start := !w.closed && !w.folders.queued && len(w.folders.unread) > 0
	w.folders.queued = w.folders.queued || start
	w.mu.Unlock()
	if start {
		passes.Go(func() { w.registerFolders(ctx, nil) })
	}
}

// registrationPass is one run over the folders that need reading.
type registrationPass struct {
	w       *worktreeWatcher
	queue   []string
	refused map[string]struct{}
	added   bool
}

// registerFolders watches the listed folders, then reads every folder whose
// watch is newer than its last reading and watches what the list left out. The
// list only sets the order: an old, moving or missing one costs no coverage,
// and folders that change during the pass report it through their own watch.
func (w *worktreeWatcher) registerFolders(ctx context.Context, listed []seedCandidate) {
	w.folders.registering.Lock()
	defer w.folders.registering.Unlock()
	pass := &registrationPass{w: w, refused: map[string]struct{}{}}
	pass.register(w.root, func() addOutcome { return w.addMeasuredDir(w.root) })
	for i, folder := range listed {
		if pass.register(folder.path, func() addOutcome { return w.addDir(folder.path, folder.cost()) }) == addExhausted {
			for _, rest := range listed[i+1:] {
				pass.refused[rest.path] = struct{}{}
			}
			break
		}
	}
	pass.takeOpen()
	pass.read(ctx)
	pass.finish(ctx, len(listed) > 0)
}

// register watches a folder unless it is watched already or gone.
func (p *registrationPass) register(path string, add func() addOutcome) addOutcome {
	if p.w.isWatchedBy(path, watchConsumerCatalog) {
		return addRegistered
	}
	p.w.mu.Lock()
	p.w.folders.running = true
	p.w.mu.Unlock()
	outcome := add()
	if outcome == addRegistered {
		p.added = true
		p.queue = append(p.queue, path)
		return outcome
	}
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return addRegistered
	}
	p.refused[path] = struct{}{}
	return outcome
}

// takeOpen empties the sets before the folders are read, so that a loss during
// the pass marks them again.
func (p *registrationPass) takeOpen() {
	p.w.mu.Lock()
	defer p.w.mu.Unlock()
	folders := &p.w.folders
	folders.queued = false
	if len(folders.unread)+len(folders.refused) == 0 {
		return
	}
	folders.running = true
	p.queue = slices.AppendSeq(p.queue, maps.Keys(folders.unread))
	p.queue = slices.AppendSeq(p.queue, maps.Keys(folders.refused))
	folders.unread, folders.refused = nil, nil
	slices.SortFunc(p.queue, func(a, b string) int {
		return cmp.Or(cmp.Compare(strings.Count(a, string(os.PathSeparator)), strings.Count(b, string(os.PathSeparator))), cmp.Compare(a, b))
	})
	p.queue = slices.Compact(p.queue)
}

func (p *registrationPass) read(ctx context.Context) {
	if len(p.queue) == 0 {
		return
	}
	root, err := os.OpenRoot(fspath.DirectoryRootPath(p.w.root))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			for _, folder := range p.queue {
				p.refused[folder] = struct{}{}
			}
			p.refused[p.w.root] = struct{}{}
		}
		p.queue = nil
		return
	}
	defer func() { _ = root.Close() }()
	for len(p.queue) > 0 && ctx.Err() == nil && !p.w.isClosed() {
		folder := p.queue[0]
		children, err := p.w.childFolders(root, folder)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			p.refused[folder] = struct{}{}
		}
		p.queue = p.queue[1:]
		for _, child := range children {
			if _, refused := p.refused[child]; !refused {
				p.register(child, func() addOutcome { return p.w.addMeasuredDir(child) })
			}
		}
	}
}

// childFolders lists the subfolders of a watched folder that the catalog enters.
func (w *worktreeWatcher) childFolders(root *os.Root, folder string) ([]string, error) {
	rel, err := filepath.Rel(w.root, folder)
	if err != nil {
		return nil, err
	}
	dir, err := root.OpenFile(rel, fspath.DirectoryOpenFlags, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	var children []string
	for {
		entries, err := dir.ReadDir(adoptReadChunk)
		for _, entry := range entries {
			childRel := filepath.ToSlash(filepath.Join(rel, entry.Name()))
			if entry.IsDir() && !privateWatcherNotice(w.root, childRel) && (w.scope == nil || w.scope.BoundaryPath(childRel, true) == "") {
				children = append(children, filepath.Join(folder, entry.Name()))
			}
		}
		if errors.Is(err, io.EOF) {
			return children, nil
		}
		if err != nil {
			return children, err
		}
	}
}

// finish records what is still open. A new opening follows added folders: what
// observers read below them before now may have changed without an event.
func (p *registrationPass) finish(ctx context.Context, listed bool) {
	w := p.w
	var delivered <-chan struct{}
	var reserved Epoch
	if p.added && w.debounce != nil {
		//nolint:contextcheck // opening resync belongs to the watcher lifecycle, not a caller's SeedExisting context
		delivered, reserved = w.debounce.NotifyOpeningResync(w.loopContext, w.root, w.incarnation)
	}
	w.mu.Lock()
	missing := len(p.refused)
	if len(p.queue) > 0 || (missing > 0 && !listed) {
		missing = max(missing, w.truncated)
	}
	for _, path := range p.queue {
		w.markUnreadLocked(path)
	}
	for path := range p.refused {
		if _, watched := w.watched[path]; !watched && path != w.root {
			path = filepath.Dir(path)
		}
		if _, watched := w.watched[path]; watched || path == w.root {
			if w.folders.refused == nil {
				w.folders.refused = map[string]struct{}{}
			}
			w.folders.refused[path] = struct{}{}
		}
	}
	if len(p.queue) > 0 {
		select {
		case w.folders.interrupted <- struct{}{}:
		default:
		}
	}
	if p.added && w.debounce != nil {
		w.noteOpeningLocked(delivered, reserved)
	}
	w.folders.running = false
	w.mu.Unlock()
	w.setTruncated(missing)
	if coverage := w.coverage(); p.added || missing > 0 {
		slog.InfoContext(ctx, "worktree watch registered folders",
			"root_hash", observability.OpaqueRootHash(w.root), "watched", coverage.Watched, "unwatched", coverage.Truncated)
	}
}

func (w *worktreeWatcher) isClosed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.closed
}

// noteOpeningLocked records the watch's latest opening. A refused reservation
// leaves a live watch unable to prove one.
func (w *worktreeWatcher) noteOpeningLocked(delivered <-chan struct{}, reserved Epoch) {
	if w.closed {
		return
	}
	if reserved.Value == 0 {
		w.faulted = true
		w.lossEpoch++
		return
	}
	w.startup.opened, w.startup.openingDelivered = reserved, delivered
}

func (w *worktreeWatcher) openingDeliveredLocked() bool {
	if w.startup.openingDelivered == nil {
		return true
	}
	select {
	case <-w.startup.openingDelivered:
		return true
	default:
		return false
	}
}
