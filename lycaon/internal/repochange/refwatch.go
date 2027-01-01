package repochange

import (
	"context"
	"errors"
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
	// files holds the checkout's own files, guarded by the repository's ops.
	files refFiles

	// looking lets one caller at a time look for the repository.
	looking sync.Mutex

	mu         sync.Mutex
	surfaces   refSurfaces
	repository *repositoryRefs
	layout     layoutState
	// asked counts the callers that wanted a look, answered those that got it.
	asked, answered uint64
	// position tells a branch that moved elsewhere from this checkout moving.
	position lastPosition
	// moving is the kind the running timer will report.
	moving   Kind
	timer    *time.Timer
	finish   func()
	work     *workscope.Group
	closed   bool
	sequence uint64
}

// layoutState is what the last look for a root's repository found.
type layoutState int

const (
	// layoutUnread is a root nobody looked at yet.
	layoutUnread layoutState = iota
	// layoutFailed is a look that could not tell which repository holds the root,
	// or whether one does. The repository from before stays.
	layoutFailed
	// layoutUnwatched is an answer that may change without an event: the .git
	// entry is, or could come to be, in a folder above the root.
	layoutUnwatched
	// layoutWatched is a repository whose .git entry lies in the root itself.
	layoutWatched
)

type gitLayout struct {
	state layoutState
	// surfaces is empty when no repository holds the root.
	surfaces refSurfaces
}

// read looks for the repository that holds the root.
func (w *refObserver) read() gitLayout {
	repo, err := w.repositories.discover(w.root)
	switch {
	case errors.Is(err, gitrepo.ErrNotRepository):
		return gitLayout{state: layoutUnwatched}
	case err != nil:
		return gitLayout{state: layoutFailed}
	}
	// One spelling for each folder lets checkouts of a repository share its watch.
	layout := gitLayout{state: layoutUnwatched, surfaces: refSurfaces{
		gitDir: gitrepo.CanonicalDir(repo.GitDir), commonDir: gitrepo.CanonicalDir(repo.CommonDir),
		worktreesDir: gitrepo.CanonicalDir(repo.WorktreesDir()),
		logDir:       gitrepo.CanonicalDir(filepath.Join(repo.GitDir, "logs")),
	}}
	if layout.surfaces.logDir == "" {
		layout.surfaces.logDir = layout.surfaces.logs()
	}
	if repo.Root == gitrepo.CanonicalDir(w.root) {
		layout.state = layoutWatched
	}
	return layout
}

// arm follows the repository that holds the root and reports what it found.
func (w *refObserver) arm(ctx context.Context) { deliver(ctx, w.follow(ctx)) }

// follow arms and returns the changes it found. The caller delivers them while
// it holds no lock, because observers may ask for the watch.
func (w *refObserver) follow(ctx context.Context) []refChange {
	if w.repositories == nil {
		return nil
	}
	w.mu.Lock()
	w.asked++
	asked := w.asked
	w.mu.Unlock()
	repository, changes := w.look(ctx, asked)
	if repository != nil {
		changes = append(changes, repository.followMoved(ctx)...)
	}
	return changes
}

// look answers every caller that asked before it started. One that asks later
// may know of a newer change and gets a look of its own.
func (w *refObserver) look(ctx context.Context, asked uint64) (*repositoryRefs, []refChange) {
	w.looking.Lock()
	defer w.looking.Unlock()
	w.mu.Lock()
	if w.closed || w.answered >= asked {
		w.mu.Unlock()
		return nil, nil
	}
	answered, before, repository := w.asked, w.layout, w.repository
	var from refSurfaces
	if repository != nil {
		from = w.surfaces
	}
	w.mu.Unlock()
	layout := w.read()
	to := from
	var changes []refChange
	if layout.state != layoutFailed {
		to = layout.surfaces
		var joined bool
		repository, joined = w.attach(layout.surfaces)
		switch {
		case joined:
			changes = repository.reopenLost(ctx)
		case repository != nil:
			changes = repository.join(ctx, w)
		}
		// A change between the look and the registration raised no event.
		if w.read() != layout {
			layout.state = layoutFailed
		}
	}
	if before != layoutUnread && to != from {
		// Everything the root said about Git was about another checkout, or none.
		w.position.note(checkoutPosition{})
		changes = append(changes, refChange{reader: w, kind: HeadMoved})
		if from.gitDir != to.gitDir || from.commonDir != to.commonDir || from.worktreesDir != to.worktreesDir {
			changes = append(changes, refChange{reader: w, kind: IndexChanged})
		}
	}
	w.mu.Lock()
	w.layout, w.answered = layout.state, answered
	w.mu.Unlock()
	return repository, changes
}

// attach acquires the watch of a repository, or leaves the one before for none,
// and reports whether the root had joined it before.
func (w *refObserver) attach(surfaces refSurfaces) (repository *repositoryRefs, joined bool) {
	w.mu.Lock()
	previous := w.repository
	if previous != nil && w.surfaces == surfaces {
		w.mu.Unlock()
		return previous, true
	}
	w.repository, w.layout = nil, layoutFailed
	w.mu.Unlock()
	if previous != nil {
		w.repositories.leave(previous, w)
	}
	if surfaces == (refSurfaces{}) {
		return nil, false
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

// changed compares one of the checkout's own files.
func (w *refObserver) changed(path string) []refChange {
	if kind := w.files.changed(path); kind != 0 {
		return []refChange{{reader: w, kind: kind}}
	}
	return nil
}

func (w *refObserver) watched() (*repositoryRefs, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.repository, w.repository != nil && !w.closed
}

// complete reports whether every change of the root's Git state raises an event.
func (w *refObserver) complete() bool {
	w.mu.Lock()
	repository, layout, closed := w.repository, w.layout, w.closed
	w.mu.Unlock()
	return closed || layout == layoutWatched && repository != nil && repository.complete()
}

// lookFailed reports whether the next event should look for the repository again.
func (w *refObserver) lookFailed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.layout == layoutFailed
}

// compareUnwatched looks for the repository of each root again if no event would
// tell that it changed, and compares the files no event speaks for.
func compareUnwatched(ctx context.Context, roots []*refObserver) {
	compared := map[*repositoryRefs]struct{}{}
	for _, w := range roots {
		w.mu.Lock()
		watched := w.layout == layoutWatched
		w.mu.Unlock()
		if !watched {
			w.arm(ctx)
		}
		repository, ok := w.watched()
		if _, again := compared[repository]; !ok || again || repository.complete() {
			continue
		}
		compared[repository] = struct{}{}
		repository.compareUnwatched(ctx)
	}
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
// what RefsChanged says, so one event covers both. A branch that moved while this
// checkout stayed is RefsChanged.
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
			if kind == HeadMoved && !w.movedSinceTold() {
				kind = RefsChanged
			}
			Notify(deliveryCtx, Event{ProjectDir: w.root, Kind: kind, Source: SourceWatcher})
		}
	})
}

// movedSinceTold reports whether the checkout stands elsewhere than when its
// observers were last told so.
func (w *refObserver) movedSinceTold() bool {
	w.mu.Lock()
	surfaces, known := w.surfaces, w.repository != nil
	w.mu.Unlock()
	if !known {
		return true
	}
	return w.position.note(surfaces.position(w.repositories.readFile))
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
