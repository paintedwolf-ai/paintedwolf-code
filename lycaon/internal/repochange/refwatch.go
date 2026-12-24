package repochange

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/workscope"
)

// Coalesces ref, lock, and reflog writes into one HeadMoved or RefsChanged event.
const refNotifyDebounce = 200 * time.Millisecond

// refObserver tracks repository metadata independently of watch coverage.
type refObserver struct {
	// root names every registration; physicalRoot is the resolved alias that
	// repository discovery reports.
	root         string
	physicalRoot string

	mu       sync.Mutex
	surfaces refSurfaces
	dirs     map[string]struct{}
	states   map[string]refFileState
	// moving is the kind the running timer will report.
	moving   Kind
	timer    *time.Timer
	finish   func()
	work     *workscope.Group
	closed   bool
	sequence uint64
}

// Roots without a repository re-arm when a .git entry appears.
func (w *refObserver) arm(register func(string) addOutcome) {
	repo, ok := w.discover()
	if !ok || repo.GitDir == "" || repo.CommonDir == "" {
		return
	}
	surfaces := refSurfaces{gitDir: repo.GitDir, commonDir: repo.CommonDir}
	dirs := make([]string, 0, 4)
	if repo.CommonDir != repo.GitDir {
		// Parent-first registration lets recursive backends share one stream.
		dirs = append(dirs, repo.CommonDir)
	}
	dirs = append(dirs,
		repo.GitDir,
		surfaces.logs(),
		surfaces.refs(),
	)
	w.mu.Lock()
	w.surfaces = surfaces
	if w.dirs == nil {
		w.dirs = map[string]struct{}{}
	}
	initial := w.states == nil
	if initial {
		w.states = map[string]refFileState{}
	}
	w.mu.Unlock()
	for _, dir := range dirs {
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			continue
		}
		w.follow(dir, register)
	}
	files := surfaces.files(func(dir string) { w.follow(dir, register) })
	// A directory event may replay after a ref write reaches disk but
	// before its notification arrives. Only the first registration sets
	// the baseline. Even an unseen path may be a pending creation.
	if initial {
		for _, path := range files {
			state := surfaces.read(path)
			w.mu.Lock()
			w.states[path] = state
			w.mu.Unlock()
		}
	}
}

func (w *refObserver) follow(dir string, register func(string) addOutcome) {
	if register(dir) != addRegistered {
		return
	}
	w.mu.Lock()
	w.dirs[dir] = struct{}{}
	w.mu.Unlock()
}

// discover reports the repository in the root's namespace, so ref
// registrations carry the names the root's own events use.
func (w *refObserver) discover() (gitrepo.Repo, bool) {
	repo, ok := gitrepo.Discover(w.root)
	if !ok {
		return repo, false
	}
	repo.Root = w.logical(repo.Root)
	repo.GitDir = w.logical(repo.GitDir)
	repo.CommonDir = w.logical(repo.CommonDir)
	return repo, true
}

// Paths outside the physical root, such as a linked worktree's common
// directory, have no logical alias and keep their resolved form.
func (w *refObserver) logical(path string) string {
	if path == "" {
		return path
	}
	rel, err := filepath.Rel(w.physicalRoot, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return path
	}
	return filepath.Join(w.root, rel)
}

func (w *refObserver) contains(name string) bool {
	dir := filepath.Dir(name)
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := w.dirs[name]; ok {
		return true
	}
	if _, ok := w.dirs[dir]; ok {
		return true
	}
	// Parent coverage includes ref and worktree administrative directories awaiting registration.
	for _, parent := range []string{w.surfaces.refs(), w.surfaces.checkouts()} {
		if _, ok := w.dirs[parent]; ok && pathBeneath(parent, dir) {
			return true
		}
	}
	return false
}

// Index changes and committed-history movement emit distinct events. A notice
// may repeat something older than the watch, so only a difference from the last
// known state counts.
func (w *refObserver) observe(ctx context.Context, ev fsnotify.Event, register func(string) addOutcome) {
	w.mu.Lock()
	surfaces := w.surfaces
	w.mu.Unlock()
	path := strings.TrimSuffix(ev.Name, ".lock")
	if path == surfaces.index() {
		if w.changed(surfaces, path) != 0 {
			Notify(ctx, Event{ProjectDir: w.root, Kind: IndexChanged, Source: SourceWatcher})
		}
		return
	}
	if surfaces.holdsFiles(path) {
		info, err := os.Stat(ev.Name)
		created := ev.Op&fsnotify.Create != 0 && err == nil && info.IsDir()
		// Git removes a lock with every write, and a folder never has that name.
		removed := ev.Op&(fsnotify.Remove|fsnotify.Rename) != 0 && ev.Name == path && !w.known(path)
		if created || removed {
			// Files inside may have come or gone without a notice of their own.
			w.reconcile(ctx, register)
			return
		}
	}
	if surfaces.decides(path) != 0 {
		w.schedule(ctx, w.changed(surfaces, path))
	}
}

// known reports whether path has been read as a file.
func (w *refObserver) known(path string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, ok := w.states[path]
	return ok
}

// reconcile compares every ref surface with its last known state. A resync, an
// overflow or a stream error can drop the events of a head move, so the loop
// calls this after each and a move made in that gap is still reported.
func (w *refObserver) reconcile(ctx context.Context, register func(string) addOutcome) {
	w.mu.Lock()
	armed := w.states != nil
	w.mu.Unlock()
	if !armed {
		w.arm(register)
		return
	}
	repo, ok := w.discover()
	if !ok || repo.GitDir == "" || repo.CommonDir == "" {
		return
	}
	surfaces := refSurfaces{gitDir: repo.GitDir, commonDir: repo.CommonDir}
	index := surfaces.index()
	if w.changed(surfaces, index) != 0 {
		Notify(ctx, Event{ProjectDir: w.root, Kind: IndexChanged, Source: SourceWatcher})
	}
	w.mu.Lock()
	paths := make(map[string]struct{}, len(w.states))
	for path := range w.states {
		paths[path] = struct{}{}
	}
	w.mu.Unlock()
	// Known paths are compared too, so a ref deleted in the gap counts as a move.
	for _, path := range surfaces.files(func(dir string) { w.follow(dir, register) }) {
		paths[path] = struct{}{}
	}
	for path := range paths {
		if path != index {
			w.schedule(ctx, w.changed(surfaces, path))
		}
	}
}

// changed compares a file with its last known state and returns what the
// difference means, or zero.
func (w *refObserver) changed(surfaces refSurfaces, path string) Kind {
	current := surfaces.read(path)
	w.mu.Lock()
	previous := w.states[path]
	w.states[path] = current
	w.mu.Unlock()
	switch {
	case previous.own != current.own:
		return surfaces.decides(path)
	case previous.refs != current.refs:
		return RefsChanged
	}
	return 0
}

// schedule reports kind after the writes of one Git command. HeadMoved includes
// what RefsChanged says, so one event covers both.
func (w *refObserver) schedule(ctx context.Context, kind Kind) {
	if kind == 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	if w.moving != HeadMoved {
		w.moving = kind
	}
	if w.timer != nil && w.timer.Stop() {
		w.finish()
	}
	if w.work == nil {
		w.work = &workscope.Group{}
	}
	deliveryCtx, finish, err := w.work.Begin(context.WithoutCancel(ctx))
	if err != nil {
		return
	}
	w.sequence++
	sequence := w.sequence
	w.finish = finish
	w.timer = time.AfterFunc(refNotifyDebounce, func() {
		defer finish()
		w.mu.Lock()
		current := !w.closed && sequence == w.sequence
		kind := w.moving
		if sequence == w.sequence {
			w.moving = 0
			w.timer = nil
			w.finish = nil
		}
		w.mu.Unlock()
		if current {
			Notify(deliveryCtx, Event{ProjectDir: w.root, Kind: kind, Source: SourceWatcher})
		}
	})
}

func (w *refObserver) close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	if w.timer != nil && w.timer.Stop() {
		w.finish()
	}
	w.timer = nil
	w.finish = nil
}

func (w *refObserver) forget(path string) {
	w.mu.Lock()
	delete(w.dirs, path)
	w.mu.Unlock()
}
