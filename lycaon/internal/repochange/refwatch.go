package repochange

import (
	"context"
	"io/fs"
	"path/filepath"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/workscope"
)

// Coalesces ref, lock, and reflog writes into one HeadMoved or RefsChanged event.
const refNotifyDebounce = 200 * time.Millisecond

// refObserver reports the Git changes of one watched root. The repository's
// watch reads what all checkouts share; the index and the logs are the
// checkout's own.
type refObserver struct {
	root         string
	repositories *repositoryWatches
	// states holds the checkout's own files, guarded by the repository's ops.
	states map[string]refFileState

	mu         sync.Mutex
	surfaces   refSurfaces
	repository *repositoryRefs
	// armed is false until the repository that holds the root is followed.
	armed bool
	// moving is the kind the running timer will report.
	moving   Kind
	timer    *time.Timer
	finish   func()
	work     *workscope.Group
	closed   bool
	sequence uint64
}

// arm follows the repository that holds the root. A root without one arms again
// when a .git entry appears.
func (w *refObserver) arm(ctx context.Context) { deliver(ctx, w.follow(ctx)) }

// follow arms and returns the changes it found. The caller delivers them while
// it holds no lock, because observers may ask for the watch.
func (w *refObserver) follow(ctx context.Context) []refChange {
	repository, joined := w.attach()
	var changes []refChange
	switch {
	case repository == nil:
	case joined:
		changes = repository.reopenLost(ctx)
	default:
		changes = repository.join(ctx, w)
	}
	w.mu.Lock()
	w.armed = true
	w.mu.Unlock()
	return changes
}

// attach acquires the watch of the repository that holds the root and reports
// whether the root had joined it before.
func (w *refObserver) attach() (repository *repositoryRefs, joined bool) {
	repo, ok := gitrepo.Discover(w.root)
	if !ok || repo.GitDir == "" || repo.CommonDir == "" || w.repositories == nil {
		return nil, false
	}
	// One spelling for each folder lets checkouts of a repository share its watch.
	surfaces := refSurfaces{gitDir: gitrepo.CanonicalDir(repo.GitDir), commonDir: gitrepo.CanonicalDir(repo.CommonDir)}
	w.mu.Lock()
	previous := w.repository
	if previous != nil && w.surfaces == surfaces {
		w.mu.Unlock()
		return previous, true
	}
	w.repository, w.armed = nil, false
	w.mu.Unlock()
	if previous != nil {
		w.repositories.leave(previous, w)
	}
	repository = w.repositories.acquire(surfaces.commonDir)
	w.mu.Lock()
	closed := w.closed
	if !closed {
		w.surfaces, w.repository = surfaces, repository
	}
	w.mu.Unlock()
	if closed {
		w.repositories.leave(repository, w)
		return nil, false
	}
	return repository, false
}

// ownFiles lists the checkout's own files that exist now.
func (w *refObserver) ownFiles() []string {
	files := []string{w.surfaces.index()}
	_ = filepath.WalkDir(w.surfaces.logs(), func(path string, entry fs.DirEntry, err error) error {
		switch {
		case err != nil || entry == nil:
			return nil //nolint:nilerr // WalkDir visitor: what went away meanwhile has no files.
		case w.surfaces.repeatsRefs(path):
			return fs.SkipDir
		case !entry.IsDir():
			files = append(files, path)
		}
		return nil
	})
	return files
}

func (w *refObserver) watched() (*repositoryRefs, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.repository, w.repository != nil && !w.closed
}

// complete reports whether every change of the root's Git state raises an event.
func (w *refObserver) complete() bool {
	w.mu.Lock()
	repository, armed, closed := w.repository, w.armed, w.closed
	w.mu.Unlock()
	return closed || armed && (repository == nil || repository.complete())
}

// tell reports one change of the repository or of the checkout's own files.
func (w *refObserver) tell(ctx context.Context, kind Kind) {
	if kind == IndexChanged {
		Notify(ctx, Event{ProjectDir: w.root, Kind: IndexChanged, Source: SourceWatcher})
		return
	}
	w.schedule(ctx, kind)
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
	w.closed = true
	if w.timer != nil && w.timer.Stop() {
		w.finish()
	}
	w.timer = nil
	w.finish = nil
	repository := w.repository
	w.repository = nil
	w.mu.Unlock()
	if repository != nil {
		w.repositories.leave(repository, w)
	}
}
