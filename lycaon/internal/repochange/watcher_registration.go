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
	"syscall"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/observability"
)

// folderRegistration tracks folders that may hold a subfolder without a watch.
// inotify watches one folder at a time, so a subfolder made before its parent
// had a watch sends no event. Reading the parent after its watch began finds it.
// The watcher's mu guards unread, refused, running, queued and reverify.
type folderRegistration struct {
	// registering lets one pass run at a time.
	registering sync.Mutex
	// unread folders make the event loop start a pass.
	unread map[string]struct{}
	// refused folders lacked capacity or permission. The next pass tries them
	// again, but they start none.
	refused map[string]struct{}
	// running holds from a pass's first new folder until its opening is reserved.
	running bool
	queued  bool
	// reverify makes the next pass watch every folder anew before it reads it,
	// because lost events may have hidden that another took its place.
	reverify bool
	// interrupted tells the event loop that a caller's pass left folders unread.
	interrupted chan struct{}
}

func (f *folderRegistration) openLocked() bool {
	return f.running || len(f.unread) > 0 || len(f.refused) > 0
}

func (f *folderRegistration) forgetLocked(path string) {
	delete(f.unread, path)
	delete(f.refused, path)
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

// markAllUnreadLocked follows lost events: any watched folder may have been
// replaced or have gained a subfolder unnoticed.
func (w *worktreeWatcher) markAllUnreadLocked() {
	if w.recursive {
		return
	}
	w.folders.reverify = true
	for path := range w.watched {
		w.markUnreadLocked(path)
	}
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
	// announce says that observers may have read below a folder before its watch.
	announce bool
	reverify bool
}

// registerFolders watches the listed folders, then reads every folder whose
// watch is newer than its last reading and watches what the list left out. The
// list only sets the order: an old or missing one costs no coverage, and folders
// that change during the pass report it through their own watch.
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

// register watches a folder unless it is watched already, gone, or no folder.
func (p *registrationPass) register(path string, add func() addOutcome) addOutcome {
	w := p.w
	w.mu.Lock()
	_, watched := w.watched[path]
	w.mu.Unlock()
	if watched || !isTreeFolder(path) {
		return addRegistered
	}
	w.mu.Lock()
	w.folders.running = true
	w.mu.Unlock()
	outcome := add()
	if outcome == addRegistered {
		p.announce = true
		p.queue = append(p.queue, path)
		return outcome
	}
	if !isTreeFolder(path) {
		return addRegistered
	}
	p.refused[path] = struct{}{}
	return outcome
}

// isTreeFolder reports whether path is, or may be, a folder of the tree itself. A
// link to a folder is none: the tree's watch does not follow it.
func isTreeFolder(path string) bool {
	info, err := os.Lstat(path)
	if err != nil {
		return !absent(err)
	}
	return info.IsDir()
}

// takeOpen empties the sets before the folders are read, so that a loss during
// the pass marks them again.
func (p *registrationPass) takeOpen() {
	p.w.mu.Lock()
	defer p.w.mu.Unlock()
	folders := &p.w.folders
	folders.queued = false
	p.reverify, folders.reverify = folders.reverify, false
	if len(folders.unread)+len(folders.refused) == 0 {
		return
	}
	folders.running = true
	p.announce = p.announce || p.reverify
	p.queue = slices.AppendSeq(p.queue, maps.Keys(folders.unread))
	p.queue = slices.AppendSeq(p.queue, maps.Keys(folders.refused))
	folders.unread, folders.refused = nil, nil
	slices.SortFunc(p.queue, func(a, b string) int {
		separator := string(os.PathSeparator)
		return cmp.Or(cmp.Compare(strings.Count(a, separator), strings.Count(b, separator)), cmp.Compare(a, b))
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
		p.queue = p.queue[1:]
		children, err := p.readFolder(root, folder)
		switch {
		case err == nil:
		case errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP):
			// The watch of the parent reports what is in its place now.
			if folder != p.w.root {
				p.w.forgetRemovedTree(folder)
			}
		default:
			p.refused[folder] = struct{}{}
		}
		for _, child := range children {
			if _, refused := p.refused[child]; !refused {
				p.register(child, func() addOutcome { return p.w.addMeasuredDir(child) })
			}
		}
	}
}

// readFolder lists the subfolders of a watched folder that the watch enters.
func (p *registrationPass) readFolder(root *os.Root, folder string) ([]string, error) {
	w := p.w
	rel, err := filepath.Rel(w.root, folder)
	if err != nil {
		return nil, err
	}
	if p.reverify {
		// The backend keeps a watch that still fits and replaces any other.
		if err := w.watcher.Add(folder); err != nil {
			return nil, err
		}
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
	announce := p.announce && w.debounce != nil
	if announce {
		//nolint:contextcheck // The opening belongs to the watch, not to the caller whose list it follows.
		delivered, reserved = w.debounce.NotifyOpeningResync(w.loopContext, w.root, w.incarnation)
	}
	w.mu.Lock()
	missing := len(p.refused)
	// Without a list only the topmost unwatched folders are known.
	if len(p.queue) > 0 || (missing > 0 && !listed) {
		missing = max(missing, w.truncated)
	}
	for _, path := range p.queue {
		w.markUnreadLocked(path)
	}
	p.keepRefusedLocked()
	w.folders.reverify = w.folders.reverify || (p.reverify && len(p.queue)+len(p.refused) > 0)
	if announce {
		w.noteOpeningLocked(delivered, reserved)
	}
	w.folders.running = false
	w.mu.Unlock()
	if len(p.queue) > 0 {
		select {
		case w.folders.interrupted <- struct{}{}:
		default:
		}
	}
	w.setTruncated(missing)
	if coverage := w.coverage(); p.announce || missing > 0 {
		slog.InfoContext(ctx, "worktree watch registered folders",
			"root_hash", observability.OpaqueRootHash(w.root), "watched", coverage.Watched, "unwatched", coverage.Truncated)
	}
}

// keepRefusedLocked keeps the watched folder whose next reading finds each
// refused one again.
func (p *registrationPass) keepRefusedLocked() {
	w := p.w
	for path := range p.refused {
		if _, watched := w.watched[path]; !watched && path != w.root {
			path = filepath.Dir(path)
		}
		if _, watched := w.watched[path]; !watched && path != w.root {
			continue
		}
		if w.folders.refused == nil {
			w.folders.refused = map[string]struct{}{}
		}
		w.folders.refused[path] = struct{}{}
	}
}

func (w *worktreeWatcher) isClosed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.closed
}
