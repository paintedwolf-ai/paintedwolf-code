package repochange

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/workscope"
)

// Coalesces ref, lock, and reflog writes into one HeadMoved event.
const refNotifyDebounce = 200 * time.Millisecond

type refFileState struct {
	digest [sha256.Size]byte
	exists bool
}

// refObserver tracks repository metadata independently of watch coverage.
type refObserver struct {
	// root names every registration; physicalRoot is the resolved alias that
	// repository discovery reports.
	root         string
	physicalRoot string

	mu       sync.Mutex
	dirs     map[string]struct{}
	states   map[string]refFileState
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
	dirs := make([]string, 0, 4)
	if repo.CommonDir != repo.GitDir {
		// Parent-first registration lets recursive backends share one stream.
		dirs = append(dirs, repo.CommonDir)
	}
	dirs = append(dirs,
		repo.GitDir,
		filepath.Join(repo.GitDir, "logs"),
		filepath.Join(repo.CommonDir, "refs", "heads"),
		filepath.Join(repo.CommonDir, "worktrees"),
	)
	if entries, err := os.ReadDir(filepath.Join(repo.CommonDir, "worktrees")); err == nil {
		for _, entry := range entries {
			if entry.IsDir() {
				dirs = append(dirs, filepath.Join(repo.CommonDir, "worktrees", entry.Name()))
			}
		}
	}
	w.mu.Lock()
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
		if register(dir) == addRegistered {
			w.mu.Lock()
			w.dirs[dir] = struct{}{}
			w.mu.Unlock()
		}
	}
	// A directory event may replay after a ref write reaches disk but
	// before its notification arrives. Only the first registration sets
	// the baseline. Even an unseen path may be a pending creation.
	if initial {
		w.seedRefState(repo)
	}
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
	// Parent coverage includes branch and worktree administrative directories awaiting registration.
	for watched := range w.dirs {
		if strings.HasSuffix(watched, string(os.PathSeparator)+filepath.Join("refs", "heads")) &&
			strings.HasPrefix(dir, watched+string(os.PathSeparator)) {
			return true
		}
		if strings.HasSuffix(watched, string(os.PathSeparator)+"worktrees") &&
			strings.HasPrefix(dir, watched+string(os.PathSeparator)) {
			return true
		}
	}
	return false
}

// Index changes and committed-history movement emit distinct events.
func (w *refObserver) observe(ctx context.Context, ev fsnotify.Event, register func(string) addOutcome) {
	if filepath.Base(ev.Name) == "index" {
		if repo, ok := w.discover(); ok && ev.Name == filepath.Join(repo.GitDir, "index") {
			if w.refChanged(ev.Name) {
				Notify(ctx, Event{ProjectDir: w.root, Kind: IndexChanged, Source: SourceWatcher})
			}
			return
		}
	}
	base := strings.TrimSuffix(filepath.Base(ev.Name), ".lock")
	dir := filepath.Dir(ev.Name)
	inWorktrees := strings.HasSuffix(dir, string(os.PathSeparator)+"worktrees") ||
		strings.Contains(dir, string(os.PathSeparator)+"worktrees"+string(os.PathSeparator))
	worktreeMeta := inWorktrees && (base == "gitdir" || base == "commondir" || base == "HEAD" || base == "locked" || base == "worktrees" || strings.HasSuffix(dir, string(os.PathSeparator)+"worktrees"))
	movement := base == "HEAD" || base == "packed-refs" ||
		strings.Contains(dir, string(os.PathSeparator)+"logs") ||
		strings.Contains(dir, filepath.Join("refs", "heads")) ||
		base == "worktrees" || worktreeMeta
	if !movement {
		return
	}
	if ev.Op&fsnotify.Create != 0 {
		if info, err := os.Stat(ev.Name); err == nil && info.IsDir() {
			// A new refs/heads or worktrees subdirectory.
			if register(ev.Name) == addRegistered {
				w.mu.Lock()
				w.dirs[ev.Name] = struct{}{}
				w.mu.Unlock()
			}
			if inWorktrees || base == "worktrees" {
				w.schedule(ctx)
			}
			return
		}
	}
	if inWorktrees && ev.Op&(fsnotify.Remove|fsnotify.Rename) != 0 && strings.HasSuffix(dir, string(os.PathSeparator)+"worktrees") {
		w.schedule(ctx)
		return
	}
	if !w.refChanged(ev.Name) {
		return
	}
	w.schedule(ctx)
}

func (w *refObserver) seedRefState(repo gitrepo.Repo) {
	for _, path := range refStateFiles(repo, nil) {
		w.rememberRefState(path)
	}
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
	index := filepath.Join(repo.GitDir, "index")
	if w.refChanged(index) {
		Notify(ctx, Event{ProjectDir: w.root, Kind: IndexChanged, Source: SourceWatcher})
	}
	// Branch directories created in the gap are registered as observe would have.
	newDir := func(dir string) {
		if register(dir) == addRegistered {
			w.mu.Lock()
			w.dirs[dir] = struct{}{}
			w.mu.Unlock()
		}
	}
	w.mu.Lock()
	paths := make(map[string]struct{}, len(w.states))
	for path := range w.states {
		paths[path] = struct{}{}
	}
	w.mu.Unlock()
	// Known paths are compared too, so a ref deleted in the gap counts as a move.
	for _, path := range refStateFiles(repo, newDir) {
		paths[path] = struct{}{}
	}
	moved := false
	for path := range paths {
		if path != index && w.refChanged(path) {
			moved = true
		}
	}
	if moved {
		w.schedule(ctx)
	}
}

// refStateFiles lists the files whose content decides HeadMoved and IndexChanged.
// branchDir, when set, receives each directory below refs/heads.
func refStateFiles(repo gitrepo.Repo, branchDir func(string)) []string {
	files := []string{
		filepath.Join(repo.GitDir, "index"),
		filepath.Join(repo.GitDir, "HEAD"),
		filepath.Join(repo.GitDir, "packed-refs"),
	}
	heads := filepath.Join(repo.CommonDir, "refs", "heads")
	for _, root := range []string{filepath.Join(repo.GitDir, "logs"), heads} {
		_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr == nil && entry != nil {
				if !entry.IsDir() {
					files = append(files, path)
				} else if branchDir != nil && root == heads && path != heads {
					branchDir(path)
				}
			}
			return nil
		})
	}
	worktreesRoot := filepath.Join(repo.CommonDir, "worktrees")
	if entries, err := os.ReadDir(worktreesRoot); err == nil {
		if branchDir != nil {
			branchDir(worktreesRoot)
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			adminDir := filepath.Join(worktreesRoot, entry.Name())
			if branchDir != nil {
				branchDir(adminDir)
			}
			for _, meta := range []string{"gitdir", "commondir", "HEAD", "locked"} {
				files = append(files, filepath.Join(adminDir, meta))
			}
		}
	}
	return files
}

func (w *refObserver) rememberRefState(path string) {
	state := readRefFileState(path)
	w.mu.Lock()
	w.states[path] = state
	w.mu.Unlock()
}

func (w *refObserver) refChanged(path string) bool {
	current := readRefFileState(path)
	w.mu.Lock()
	previous, known := w.states[path]
	w.states[path] = current
	w.mu.Unlock()
	if !known {
		return current.exists
	}
	return previous != current
}

// maxHashedRefFile bounds what one event reads; a larger index counts as
// changed when its size or time does.
const maxHashedRefFile = 256 << 20

func readRefFileState(path string) refFileState {
	file, err := gitrepo.File(path).Open()
	if err != nil {
		return refFileState{}
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return refFileState{}
	}
	sum := sha256.New()
	if info.Size() > maxHashedRefFile {
		fmt.Fprintf(sum, "%d %d", info.Size(), info.ModTime().UnixNano())
	} else if _, err := io.Copy(sum, io.LimitReader(file, maxHashedRefFile)); err != nil {
		return refFileState{}
	}
	return refFileState{digest: [sha256.Size]byte(sum.Sum(nil)), exists: true}
}

func (w *refObserver) schedule(ctx context.Context) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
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
		if sequence == w.sequence {
			w.timer = nil
			w.finish = nil
		}
		w.mu.Unlock()
		if current {
			Notify(deliveryCtx, Event{ProjectDir: w.root, Kind: HeadMoved, Source: SourceWatcher})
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
