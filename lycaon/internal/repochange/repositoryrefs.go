package repochange

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/fsnotify/fsnotify"
	"github.com/lycaon/lycaon/internal/descriptors"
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
	// recursive means one registration observes every folder beneath it.
	recursive bool

	mu       sync.Mutex
	byFolder map[string]*repositoryRefs
}

func newRepositoryWatches(maxDirs int, budget *descriptors.WatchRegistrations, work *workscope.Group) *repositoryWatches {
	return &repositoryWatches{
		maxDirs: maxDirs, budget: budget, work: work, open: openPlatformWatcher, readFile: os.ReadFile,
		recursive: descriptors.RecursiveWatch, byFolder: map[string]*repositoryRefs{},
	}
}

func (r *repositoryWatches) acquire(commonDir string) *repositoryRefs {
	r.mu.Lock()
	defer r.mu.Unlock()
	repository := r.byFolder[commonDir]
	if repository == nil {
		repository = &repositoryRefs{
			watches:  r,
			surfaces: refSurfaces{gitDir: commonDir, commonDir: commonDir},
			states:   map[string]refFileState{},
			readers:  map[*refObserver]struct{}{},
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
	states   map[string]refFileState
	baseline bool
	readers  map[*refObserver]struct{}

	mu     sync.Mutex
	stream PlatformWatcher
	stop   chan struct{}
	// drains asks the stream's loop to handle every event it already holds.
	drains chan chan struct{}
	// folders maps each registered folder to its descriptor cost.
	folders map[string]int
	// refused holds the folders that exist and have no watch.
	refused map[string]struct{}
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
		r.ops.Unlock()
		return nil
	}
	changes := r.reopenLocked(ctx)
	r.followOwn(reader)
	reader.states = map[string]refFileState{}
	for _, path := range reader.ownFiles() {
		reader.states[path] = reader.surfaces.read(path, r.watches.readFile)
	}
	r.readers[reader] = struct{}{}
	r.ops.Unlock()
	r.report()
	return changes
}

func (r *repositoryRefs) drop(reader *refObserver) {
	r.ops.Lock()
	defer r.ops.Unlock()
	delete(r.readers, reader)
	logs := reader.surfaces.logs()
	for other := range r.readers {
		if other.surfaces.logs() == logs {
			return
		}
	}
	r.forget(logs)
}

// reopenLost replaces a stream that failed or whose folder was replaced.
func (r *repositoryRefs) reopenLost(ctx context.Context) []refChange {
	r.ops.Lock()
	defer r.ops.Unlock()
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
	return r.compareEverything()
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
	changes := r.compareEverything()
	r.ops.Unlock()
	r.report()
	deliver(ctx, changes)
}

func (r *repositoryRefs) compareEverything() []refChange {
	changes := r.compare(r.surfaces.commonDir)
	for reader := range r.readers {
		changes = append(changes, r.compareOwn(reader)...)
	}
	return changes
}

// observe compares what one notice is about. A notice may repeat something
// older than the watch, so only a difference from the last known state counts.
func (r *repositoryRefs) observe(ctx context.Context, ev fsnotify.Event) {
	path := strings.TrimSuffix(ev.Name, ".lock")
	r.ops.Lock()
	changes := r.observeOwn(path)
	switch removed := ev.Op&(fsnotify.Remove|fsnotify.Rename) != 0 && ev.Name == path; {
	case path == r.surfaces.commonDir:
		if removed {
			changes = append(changes, r.replaced(ctx)...)
		}
	case r.surfaces.own(path):
	case r.surfaces.holdsFiles(path):
		info, err := os.Stat(ev.Name)
		created := ev.Op&fsnotify.Create != 0 && err == nil && info.IsDir()
		_, known := r.states[path]
		if removed && !known {
			r.forget(path)
		}
		if created || removed && !known {
			// Files inside may have come or gone without a notice of their own.
			changes = append(changes, r.compare(path)...)
			for reader := range r.readers {
				if pathWithin(path, reader.surfaces.gitDir) {
					changes = append(changes, r.compareOwn(reader)...)
				}
			}
		} else if r.surfaces.decides(path) != 0 {
			changes = append(changes, r.everyone(r.changed(path))...)
		}
	case r.surfaces.decides(path) != 0:
		changes = append(changes, r.everyone(r.changed(path))...)
	}
	if descriptors.WatchEntryDescriptors && ev.Op&(fsnotify.Create|fsnotify.Remove|fsnotify.Rename) != 0 {
		r.reprice(filepath.Dir(ev.Name))
	}
	r.ops.Unlock()
	r.report()
	deliver(ctx, changes)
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

func (r *repositoryRefs) observeOwn(path string) []refChange {
	var changes []refChange
	for reader := range r.readers {
		if path == reader.surfaces.logs() {
			r.followOwn(reader)
			changes = append(changes, r.compareOwn(reader)...)
		} else if reader.surfaces.own(path) {
			changes = append(changes, r.ownChanged(reader, path)...)
		}
	}
	return changes
}

func (r *repositoryRefs) compareOwn(reader *refObserver) []refChange {
	paths := map[string]struct{}{}
	for path := range reader.states {
		paths[path] = struct{}{}
	}
	for _, path := range reader.ownFiles() {
		paths[path] = struct{}{}
	}
	var changes []refChange
	for path := range paths {
		changes = append(changes, r.ownChanged(reader, path)...)
	}
	return changes
}

func (r *repositoryRefs) ownChanged(reader *refObserver, path string) []refChange {
	kind := reader.surfaces.decides(path)
	if kind == 0 {
		return nil
	}
	current := reader.surfaces.read(path, r.watches.readFile)
	if !remember(reader.states, path, current) {
		return nil
	}
	return []refChange{{reader: reader, kind: kind}}
}

// remember stores what a file holds and reports whether that is new.
func remember(states map[string]refFileState, path string, current refFileState) bool {
	previous := states[path]
	if current == (refFileState{}) {
		delete(states, path)
	} else {
		states[path] = current
	}
	return previous != current
}

// compare reads the shared files at and below path and those known to have
// been there. The first comparison is the starting point and reports nothing.
func (r *repositoryRefs) compare(path string) []refChange {
	paths := map[string]struct{}{}
	for known := range r.states {
		if pathWithin(path, known) {
			paths[known] = struct{}{}
		}
	}
	for _, file := range r.surfaces.below(path, r.follow) {
		paths[file] = struct{}{}
	}
	for reader := range r.readers {
		if pathWithin(path, reader.surfaces.gitDir) {
			r.followOwn(reader)
		}
	}
	r.dropGoneRefusals()
	var kind Kind
	for file := range paths {
		if changed := r.changed(file); kind != HeadMoved && changed != 0 {
			kind = changed
		}
	}
	if !r.baseline {
		r.baseline = true
		return nil
	}
	return r.everyone(kind)
}

func (r *repositoryRefs) changed(path string) Kind {
	previous := r.states[path]
	current := r.surfaces.read(path, r.watches.readFile)
	if !remember(r.states, path, current) {
		return 0
	}
	if previous.own != current.own {
		return r.surfaces.decides(path)
	}
	return RefsChanged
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

// compareUnwatched reads the files no event speaks for, and watches their
// folders if that is possible now.
func (r *repositoryRefs) compareUnwatched(ctx context.Context) {
	r.ops.Lock()
	r.mu.Lock()
	lost, refused := r.lost, slices.Sorted(maps.Keys(r.refused))
	r.mu.Unlock()
	var changes []refChange
	if lost {
		changes = r.reopenLocked(ctx)
	} else if len(refused) > 0 {
		covered := ""
		for _, folder := range refused {
			if covered == "" || !pathWithin(covered, folder) {
				covered = folder
				changes = append(changes, r.compare(folder)...)
			}
		}
		for reader := range r.readers {
			if slices.Contains(refused, reader.surfaces.gitDir) || slices.Contains(refused, reader.surfaces.logs()) {
				r.followOwn(reader)
				changes = append(changes, r.compareOwn(reader)...)
			}
		}
	}
	r.ops.Unlock()
	r.report()
	deliver(ctx, changes)
}

func isFolder(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
