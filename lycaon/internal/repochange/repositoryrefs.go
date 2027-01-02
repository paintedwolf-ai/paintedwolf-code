package repochange

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/fsnotify/fsnotify"

	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/workscope"
)

// repositoryWatches holds one watch for each repository with a watched
// checkout, so its refs cost the same however many checkouts are open.
type repositoryWatches struct {
	maxDirs  int
	budget   *descriptors.WatchRegistrations
	work     *workscope.Group
	open     func(string) (PlatformWatcher, error)
	readFile func(string) ([]byte, error)
	readDir  func(string) ([]os.DirEntry, error)
	discover func(string) (gitrepo.Repo, error)
	// recursive means one registration observes every folder beneath it.
	recursive bool

	mu       sync.Mutex
	byFolder map[string]*repositoryRefs
}

// maxHashedRefFile bounds what one event reads; a larger index counts as
// changed when its size or time does.
const maxHashedRefFile = 256 << 20

func readRefFile(path string) ([]byte, error) {
	file, err := gitrepo.File(path).Open()
	if err != nil {
		if errors.Is(err, gitrepo.ErrNotAFile) {
			if info, statErr := os.Stat(path); statErr == nil && info.IsDir() {
				return nil, syscall.EISDIR
			}
		}
		return nil, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > maxHashedRefFile {
		return fmt.Appendf(nil, "%d %d", info.Size(), info.ModTime().UnixNano()), nil
	}
	return io.ReadAll(io.LimitReader(file, maxHashedRefFile))
}

func newRepositoryWatches(maxDirs int, budget *descriptors.WatchRegistrations, work *workscope.Group) *repositoryWatches {
	return &repositoryWatches{
		maxDirs: maxDirs, budget: budget, work: work, open: openPlatformWatcher, readFile: readRefFile, readDir: os.ReadDir,
		discover:  gitrepo.Discover,
		recursive: descriptors.RecursiveWatch, byFolder: map[string]*repositoryRefs{},
	}
}

func (r *repositoryWatches) acquire(commonDir string) *repositoryRefs {
	r.mu.Lock()
	defer r.mu.Unlock()
	repository := r.byFolder[commonDir]
	if repository == nil {
		surfaces := refSurfaces{gitDir: commonDir, commonDir: commonDir}
		repository = &repositoryRefs{
			watches:  r,
			surfaces: surfaces,
			files:    r.files(surfaces),
			readers:  map[*refObserver]struct{}{},
			moved:    map[*refObserver]struct{}{},
			folders:  map[string]int{},
			refused:  map[string]struct{}{},
		}
		r.byFolder[commonDir] = repository
	}
	repository.users++
	return repository
}

// leave ends one checkout's use; the last one closes the watch.
func (r *repositoryWatches) leave(repository *repositoryRefs, reader *refObserver) {
	repository.drop(reader)
	r.mu.Lock()
	repository.users--
	last := repository.users == 0
	if last {
		delete(r.byFolder, repository.surfaces.commonDir)
	}
	r.mu.Unlock()
	if last {
		repository.close()
	}
}

// repositoryRefs watches the Git folder all checkouts of one repository share
// and tells each open checkout what changed.
type repositoryRefs struct {
	watches  *repositoryWatches
	surfaces refSurfaces
	// users counts the checkouts that hold this watch, guarded by watches.mu.
	users int

	// ops lets one caller at a time register folders and compare files. It is
	// never held while observers run.
	ops      sync.Mutex
	files    refFiles
	baseline bool
	readers  map[*refObserver]struct{}
	// moved holds the checkouts whose .git entry or commondir file no longer
	// leads here. They look for their repository again once ops is free.
	moved map[*refObserver]struct{}

	mu     sync.Mutex
	stream PlatformWatcher
	stop   chan struct{}
	// drains asks the stream's loop to handle every event it already holds.
	drains chan chan struct{}
	// folders maps each registered folder to its descriptor cost.
	folders map[string]int
	// refused holds the folders that exist and have no watch.
	refused map[string]struct{}
	// unread means a file or folder could not be read.
	unread bool
	// lost means the stream failed or its folder was replaced.
	lost     bool
	closed   bool
	reported bool
}

// refChange is one change to tell one checkout about.
type refChange struct {
	reader *refObserver
	kind   Kind
}

func deliver(ctx context.Context, changes []refChange) {
	for _, change := range changes {
		change.reader.tell(ctx, change.kind)
	}
}

// join adds a checkout and returns what it found changed for the others. What
// the checkout's files hold now is its starting point.
func (r *repositoryRefs) join(ctx context.Context, reader *refObserver) []refChange {
	r.ops.Lock()
	// A checkout that closed since it acquired the watch was dropped already.
	if current, open := reader.watched(); !open || current != r {
		r.unlock()
		return nil
	}
	changes := r.reopenLocked(ctx)
	r.followOwn(reader)
	// The files are read after it: a move in between is then a difference in both.
	reader.position.note(reader.surfaces.position(r.watches.readFile))
	reader.files = r.watches.files(reader.surfaces)
	r.compareOwn(reader)
	r.readers[reader] = struct{}{}
	r.unlock()
	r.report()
	return changes
}

// finish ends an operation that compared files and reports what it found.
func (r *repositoryRefs) finish(ctx context.Context, changes []refChange) {
	r.unlock()
	r.report()
	deliver(ctx, append(changes, r.followMoved(ctx)...))
}

// followMoved lets the checkouts that lead elsewhere follow their repository.
// The caller holds no lock.
func (r *repositoryRefs) followMoved(ctx context.Context) []refChange {
	r.ops.Lock()
	moved := slices.Collect(maps.Keys(r.moved))
	clear(r.moved)
	r.ops.Unlock()
	var changes []refChange
	for _, reader := range moved {
		changes = append(changes, reader.follow(ctx)...)
	}
	return changes
}

// unlock ends an operation under ops and keeps whether every file was read.
func (r *repositoryRefs) unlock() {
	unread := !r.files.complete()
	for reader := range r.readers {
		unread = unread || !reader.files.complete()
	}
	r.mu.Lock()
	r.unread = unread
	r.mu.Unlock()
	r.ops.Unlock()
}

func (r *repositoryRefs) drop(reader *refObserver) {
	r.ops.Lock()
	defer r.unlock()
	delete(r.readers, reader)
	delete(r.moved, reader)
	r.releaseFolders(func(folder string) bool {
		if !reader.surfaces.needsFolder(folder) {
			return false
		}
		if folder == r.surfaces.commonDir || r.surfaces.holdsFiles(folder) {
			return false
		}
		for other := range r.readers {
			if other.surfaces.needsFolder(folder) {
				return false
			}
		}
		return true
	})
}

// reopenLost replaces a stream that failed or whose folder was replaced.
func (r *repositoryRefs) reopenLost(ctx context.Context) []refChange {
	r.ops.Lock()
	defer r.unlock()
	return r.reopenLocked(ctx)
}

func (r *repositoryRefs) reopenLocked(ctx context.Context) []refChange {
	r.mu.Lock()
	live := r.closed || r.stream != nil && !r.lost
	r.mu.Unlock()
	if live {
		return nil
	}
	r.openStream(ctx)
	return r.compare(r.surfaces.commonDir)
}

func (r *repositoryRefs) close() {
	r.mu.Lock()
	r.closed = true
	stream := r.releaseLocked()
	r.mu.Unlock()
	if stream != nil {
		_ = stream.Close()
	}
}

// compareAll follows events that were dropped, whatever they were about.
func (r *repositoryRefs) compareAll(ctx context.Context) {
	r.ops.Lock()
	r.finish(ctx, r.compare(r.surfaces.commonDir))
}

// observe compares what one notice is about. A notice may repeat something
// older than the watch, so only a difference from the last known state counts.
func (r *repositoryRefs) observe(ctx context.Context, ev fsnotify.Event) {
	path := strings.TrimSuffix(ev.Name, ".lock")
	r.ops.Lock()
	removed := ev.Op&(fsnotify.Remove|fsnotify.Rename) != 0 && ev.Name == path
	came := ev.Op&fsnotify.Create != 0 && ev.Name == path
	// Several checkouts can register the same subtree. Drop a displaced
	// registration once, before any of them follow its replacement.
	if removed && path != r.surfaces.commonDir {
		r.forget(path)
	}
	changes := r.observeOwn(path, removed, came)
	switch {
	case path == r.surfaces.commonDir:
		if removed {
			changes = append(changes, r.replaced(ctx)...)
		} else if came {
			changes = append(changes, r.compare(path)...)
		}
	case r.surfaces.own(path):
	case r.surfaces.holdsFiles(path):
		created := ev.Op&fsnotify.Create != 0 && isFolder(ev.Name)
		_, known := r.files.states[path]
		// Files inside may have come or gone without a notice of their own.
		inside := created || removed && !known
		if !inside {
			changes = append(changes, r.everyone(r.files.changed(path))...)
		}
		if inside || r.files.isUnlisted(path) {
			changes = append(changes, r.compare(path)...)
		}
	case r.surfaces.decides(path) != 0:
		changes = append(changes, r.everyone(r.files.changed(path))...)
	}
	if descriptors.WatchEntryDescriptors && ev.Op&(fsnotify.Create|fsnotify.Remove|fsnotify.Rename) != 0 {
		r.reprice(filepath.Dir(ev.Name))
	}
	r.finish(ctx, changes)
}

// replaced handles a Git folder that was moved or deleted. One that is back
// already gets a new watch here; otherwise the checkout arms again.
func (r *repositoryRefs) replaced(ctx context.Context) []refChange {
	if !r.watches.recursive {
		r.mu.Lock()
		r.lost = true
		r.mu.Unlock()
		if isFolder(r.surfaces.commonDir) {
			return r.reopenLocked(ctx)
		}
	}
	return r.compare(r.surfaces.commonDir)
}

// observeOwn compares the own files one notice is about. A folder of logs that
// came or went brings or takes files without a notice of their own.
func (r *repositoryRefs) observeOwn(notice string, removed, came bool) []refChange {
	var changes []refChange
	for reader := range r.readers {
		path := reader.surfaces.logNotice(notice)
		_, listed := reader.files.listed[path]
		switch {
		case path == reader.surfaces.commondir():
			r.confirm(reader)
			continue
		case reader.surfaces.own(path):
			changes = append(changes, reader.changed(path)...)
		}
		ownCheckoutsDir := reader.surfaces.ownCheckouts() &&
			(path == reader.surfaces.checkouts() || filepath.Dir(path) == reader.surfaces.checkouts())
		replaced := (removed || came) && !pathWithin(r.surfaces.commonDir, path) && pathWithin(path, reader.surfaces.gitDir)
		if replaced || path == reader.surfaces.logs() && (removed || came) {
			r.confirm(reader)
		}
		if replaced || path == reader.surfaces.logs() || ownCheckoutsDir || reader.files.isUnlisted(path) || listed && (removed || came) {
			r.followOwn(reader)
			changes = append(changes, r.compareOwn(reader)...)
		}
	}
	return changes
}

// confirm notes a checkout whose files no longer lead to this repository, or that
// could not tell where they lead.
func (r *repositoryRefs) confirm(reader *refObserver) {
	if reader.lookFailed() || reader.read().surfaces != reader.surfaces {
		r.moved[reader] = struct{}{}
	}
}

func (r *repositoryRefs) compareOwn(reader *refObserver) []refChange {
	r.dropGoneFolders(reader.surfaces.logDir)
	paths := reader.files.known(reader.surfaces.gitDir)
	paths[reader.surfaces.index()] = struct{}{}
	if head := reader.surfaces.privateHead(); head != "" {
		paths[head] = struct{}{}
	}
	logs := reader.surfaces.logs()
	followLog := func(folder string) {
		rel, _ := filepath.Rel(logs, folder)
		r.follow(filepath.Join(reader.surfaces.logDir, rel))
	}
	for _, path := range reader.surfaces.logsBelow(logs, followLog, reader.files.list) {
		paths[path] = struct{}{}
	}
	if reader.surfaces.ownCheckouts() {
		r.dropGoneFolders(reader.surfaces.checkouts())
		maps.Copy(paths, reader.files.known(reader.surfaces.checkouts()))
		for _, path := range reader.surfaces.below(reader.surfaces.checkouts(), r.follow, reader.files.list) {
			paths[path] = struct{}{}
		}
	}
	r.dropGoneRefusals()
	var changes []refChange
	for path := range paths {
		changes = append(changes, reader.changed(path)...)
	}
	return changes
}

// compare reads the shared files at and below path, those known to have been
// there, and the own files of each checkout whose folder lies there. The first
// comparison of shared files is the starting point and reports nothing.
func (r *repositoryRefs) compare(path string) []refChange {
	r.dropGoneFolders(path)
	paths := r.files.known(path)
	for _, file := range r.surfaces.below(path, r.follow, r.files.list) {
		paths[file] = struct{}{}
	}
	var changes []refChange
	for reader := range r.readers {
		if path == r.surfaces.commonDir || pathWithin(path, reader.surfaces.gitDir) {
			r.confirm(reader)
			r.followOwn(reader)
			changes = append(changes, r.compareOwn(reader)...)
		}
	}
	r.dropGoneRefusals()
	var kind Kind
	for file := range paths {
		if changed := r.files.changed(file); kind != HeadMoved && changed != 0 {
			kind = changed
		}
	}
	if !r.baseline {
		r.baseline = true
		return changes
	}
	return append(changes, r.everyone(kind)...)
}

func (r *repositoryRefs) everyone(kind Kind) []refChange {
	if kind == 0 {
		return nil
	}
	changes := make([]refChange, 0, len(r.readers))
	for reader := range r.readers {
		changes = append(changes, refChange{reader: reader, kind: kind})
	}
	return changes
}

// compareUnwatched reads the files no event speaks for and those that could not
// be read, and watches their folders if that is possible now.
func (r *repositoryRefs) compareUnwatched(ctx context.Context) {
	r.ops.Lock()
	r.mu.Lock()
	lost, refused := r.lost, slices.Collect(maps.Keys(r.refused))
	r.mu.Unlock()
	var changes []refChange
	if lost {
		changes = r.reopenLocked(ctx)
	} else {
		covered := ""
		paths := slices.Concat(refused, slices.Collect(maps.Keys(r.files.unread)), slices.Collect(maps.Keys(r.files.unlisted)))
		slices.Sort(paths)
		for _, path := range paths {
			if covered == "" || !pathWithin(covered, path) {
				covered = path
				changes = append(changes, r.compare(path)...)
			}
		}
		for reader := range r.readers {
			if !reader.files.complete() || slices.ContainsFunc(refused, func(folder string) bool {
				return pathWithin(reader.surfaces.logDir, folder) ||
					(reader.surfaces.ownCheckouts() && pathWithin(reader.surfaces.checkouts(), folder))
			}) {
				r.followOwn(reader)
				changes = append(changes, r.compareOwn(reader)...)
			}
		}
	}
	r.finish(ctx, changes)
}
