package privategit

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/layeredfs"
)

// ManagerConfig configures a private worker Git Manager.
type ManagerConfig struct {
	BackingDir              string
	Store                   *RetainedObjectStore
	MaxCaptureRetries       int
	CaptureAttemptHook      func(worktreeDir string, attempt int)
	FailObjectImportHook    func(viewID, repoRel string) error
	FailObjectRetentionHook func(viewID, repoRel string) error
	FailRepoStateWriteHook  func(viewID, repoRel, status string) error
}

type gitOverlaySyncer interface {
	SyncGitOverlayTo(rootID, repoRel, privGitDir string) error
}

type managedView struct {
	viewID      string
	workerID    string
	rootID      string
	trunkDir    string
	worktreeDir string
	// The canonical paths are resolved once, before a lock is taken to compare them.
	canonWorktreeDir string
	canonTrunkDir    string
	canonBranchDir   string
	// branchDir is the worker's folder: the primary root's worktree, or the folder that holds it.
	branchDir string
	// coreViewID is set on a non-primary root of a mounted view, whose Core that view holds.
	coreViewID        string
	materialized      bool
	kernelMounted     bool
	core              *layeredfs.Core
	syncer            gitOverlaySyncer
	authorizedGitDirs []string

	mu           sync.Mutex
	accessOrigin AccessOrigin
	repos        map[string]*initializedRepo
	starts       map[string]*repoStart
	released     bool

	// keeping is taken by whoever adds to a lease of the view. keepers add what its repositories started
	// from, until keepCtx ends.
	keeping     chan struct{}
	keepers     sync.WaitGroup
	keepCtx     context.Context
	stopKeeping context.CancelFunc
}

// Manager coordinates lazy mounted repository initialization, materialized seed
// repository preparation, and checkpoint export.
type Manager struct {
	cfg             ManagerConfig
	canonBackingDir string
	store           *RetainedObjectStore

	mu              sync.RWMutex
	views           map[string]*managedView
	viewsByWorker   map[string]*managedView
	viewsByWorktree map[string]*managedView
	mountBindings   map[string]MountedViewBinding
}

func retainedStoreDir(backing string) string { return filepath.Join(backing, "retained-store") }

// RetainedObjectsDir is where a manager's repositories borrow objects from, which a worker's own
// git reads through its alternates.
func RetainedObjectsDir(backing string) string {
	return filepath.Join(retainedStoreDir(backing), "objects")
}

func viewDirUnder(backing, viewID string) string { return filepath.Join(backing, "views", viewID) }

// privateRepositoriesDir holds the repositories of one mounted view. The view's worker reaches them
// only through its mount.
func privateRepositoriesDir(backing, viewID string) string {
	return filepath.Join(viewDirUnder(backing, viewID), "private-git")
}

// RepositoriesDir holds the private repositories of a mounted view.
func (m *Manager) RepositoriesDir(viewID string) string {
	return privateRepositoriesDir(m.cfg.BackingDir, viewID)
}

func privateGitDirUnder(backing, viewID, repoRel string) string {
	return filepath.Join(privateRepositoriesDir(backing, viewID), sanitizeRepoKey(repoRel), ".git")
}

// NewManager creates a private Git Manager backed by an engine-retained object store.
func NewManager(cfg ManagerConfig) (*Manager, error) {
	if cfg.BackingDir == "" {
		return nil, fmt.Errorf("privategit: BackingDir is required")
	}
	absBacking, err := filepath.Abs(cfg.BackingDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(absBacking, 0o755); err != nil {
		return nil, err
	}
	store := cfg.Store
	if store == nil {
		store, err = NewRetainedObjectStore(retainedStoreDir(absBacking))
		if err != nil {
			return nil, err
		}
	}
	cfg.BackingDir = absBacking
	cfg.Store = store
	return &Manager{
		cfg:             cfg,
		canonBackingDir: canonicalCleanPath(absBacking),
		store:           store,
		views:           make(map[string]*managedView),
		viewsByWorker:   make(map[string]*managedView),
		viewsByWorktree: make(map[string]*managedView),
		mountBindings:   make(map[string]MountedViewBinding),
	}, nil
}

// Store returns the underlying engine-retained Git object store.
func (m *Manager) Store() *RetainedObjectStore {
	return m.store
}

func (view *managedView) resolvePaths() {
	if view.canonWorktreeDir == "" {
		if view.kernelMounted {
			view.canonWorktreeDir = canonicalMountPath(view.worktreeDir)
		} else {
			view.canonWorktreeDir = canonicalCleanPath(view.worktreeDir)
		}
	}
	view.canonTrunkDir = canonicalCleanPath(view.trunkDir)
	if view.branchDir == view.worktreeDir {
		view.canonBranchDir = view.canonWorktreeDir
	} else {
		view.canonBranchDir = canonicalCleanPath(view.branchDir)
	}
}

func registerManagedView(m *Manager, view *managedView) {
	view.starts = make(map[string]*repoStart)
	view.keeping = make(chan struct{}, 1)
	view.keepCtx, view.stopKeeping = context.WithCancel(gitexec.WithHostPurpose(context.Background(), "private_git_retention"))
	view.resolvePaths()
	m.mu.Lock()
	m.views[view.viewID] = view
	if view.workerID != "" {
		m.viewsByWorker[view.workerID] = view
	}
	if wt := view.canonWorktreeDir; wt != "" {
		m.viewsByWorktree[wt] = view
	}
	m.mu.Unlock()
	registerActiveView(m, view)
}

// InterceptGitAccess implements layeredfs.GitInterceptor to initialize private Git
// metadata on first .git lookup or repository tool invocation.
func (m *Manager) InterceptGitAccess(
	viewID string,
	qpath layeredfs.QualifiedPath,
	writeIntent bool,
) (layeredfs.GitInterceptOutcome, error) {
	view, err := viewServingRoot(m, viewID, qpath.RootID)
	if err != nil {
		return layeredfs.GitInterceptOutcome{}, layeredfs.ErrGitPending
	}
	outcome, err := interceptViewAccess(m, view, qpath, writeIntent, func(repoRel string) error {
		start, err := view.joinStart(context.Background(), m, repoRel, startForFolder)
		if start == nil {
			return err
		}
		return &layeredfs.GitPreparingError{Done: start.done}
	})
	if errors.Is(err, ErrNoSourceRepository) {
		if writeIntent {
			// Genuinely no source repository ever lived here, so what the worker creates is its own:
			// private nodes in Core, which reach neither the source nor a checkpoint's promotable changes.
			return layeredfs.GitInterceptOutcome{Intercepted: true}, nil
		}
		return layeredfs.GitInterceptOutcome{}, fs.ErrNotExist
	}
	return outcome, err
}

// viewServingRoot finds the managed view for one root of a Core. A root with no managed view has
// no private repository, so its source metadata stays unreachable.
func viewServingRoot(m *Manager, viewID, rootID string) (*managedView, error) {
	view, err := getManagedView(m, viewID)
	if err != nil || rootID == "" || view.rootID == rootID {
		return view, err
	}
	return getManagedView(m, SecondaryViewID(viewID, rootID))
}

// interceptViewAccess admits an access to .git once prepare has the repository ready.
func interceptViewAccess(m *Manager, view *managedView, qpath layeredfs.QualifiedPath, writeIntent bool, prepare func(repoRel string) error) (layeredfs.GitInterceptOutcome, error) {
	repoRel, subRel, isGit := splitGitRelPath(qpath.Rel)
	if !isGit {
		return layeredfs.GitInterceptOutcome{}, nil
	}
	if err := refuseProjectObjects(subRel, writeIntent); err != nil {
		return layeredfs.GitInterceptOutcome{}, err
	}

	view.mu.Lock()
	origin := view.accessOrigin
	view.mu.Unlock()
	if origin == OriginNativeTool && writeIntent {
		return layeredfs.GitInterceptOutcome{}, ErrNativeToolGitMutationForbidden
	}
	if !view.materialized {
		if err := verifyActiveMountedView(m, view, "", ""); err != nil {
			return layeredfs.GitInterceptOutcome{}, fmt.Errorf("%w: %w", layeredfs.ErrGitPending, err)
		}
	}

	if err := prepare(cleanSlashRel(repoRel)); err != nil {
		return layeredfs.GitInterceptOutcome{}, err
	}
	return layeredfs.GitInterceptOutcome{Intercepted: true}, nil
}

// openForHost readies the repository for an operation of the host, which may write to it.
func openForHost(ctx context.Context, m *Manager, view *managedView, repoRel string) error {
	rel := ".git"
	if repoRel != "." {
		rel = repoRel + "/.git"
	}
	_, err := interceptViewAccess(m, view, layeredfs.QualifiedPath{RootID: view.rootID, Rel: rel}, true, func(repoRel string) error {
		return ensureViewRepoInitialized(ctx, m, view, repoRel)
	})
	return err
}

// UnpreparedRepository describes a repository's .git folder while the repository is not ready. Asking
// starts nothing.
func (m *Manager) UnpreparedRepository(viewID string, qpath layeredfs.QualifiedPath) (layeredfs.LowerEntry, bool) {
	repoRel, sub, isGit := splitGitRelPath(qpath.Rel)
	if !isGit || sub != "." {
		return layeredfs.LowerEntry{}, false
	}
	view, err := viewServingRoot(m, viewID, qpath.RootID)
	if err != nil || view.materialized || !view.unprepared(cleanSlashRel(repoRel)) {
		return layeredfs.LowerEntry{}, false
	}
	source, found := view.sourceRepository(repoRel)
	if !found {
		return layeredfs.LowerEntry{}, false
	}
	return gitFolderEntry(fileInfoToLowerEntry(source)), true
}

// CheckNativeToolPath enforces the native file-tool restriction on direct .git mutations.
func CheckNativeToolPath(relPath string, writeIntent bool) error {
	if _, _, isGit := splitGitRelPath(relPath); isGit && writeIntent {
		return ErrNativeToolGitMutationForbidden
	}
	return nil
}

// RepoMetrics returns the initialization state and metrics for repoRel in viewID.
func (m *Manager) RepoMetrics(viewID, repoRel string) (InitMetrics, bool) {
	view, err := getManagedView(m, viewID)
	if err != nil {
		return InitMetrics{State: StateUninitialized}, false
	}
	repoRel = cleanSlashRel(repoRel)
	view.mu.Lock()
	defer view.mu.Unlock()
	repo, ok := view.repos[repoRel]
	if !ok || repo == nil {
		return InitMetrics{State: StateUninitialized}, false
	}
	return repo.metrics, true
}

// Close stops background retention and start work for all live views.
func (m *Manager) Close() {
	if m == nil {
		return
	}
	m.mu.Lock()
	views := make([]*managedView, 0, len(m.views))
	for _, view := range m.views {
		views = append(views, view)
	}
	m.mu.Unlock()
	for _, view := range views {
		view.endStarts()
	}
}

// ReleaseView releases active view leases from the retained store without invalidating
// any retained checkpoint leases.
// ReleaseView releases a view's mount bindings, secondary views, and active repository leases.
// The view remains registered in m.views until its secondary views and leases are released so a
// failed release can be retried cleanly.
func (m *Manager) ReleaseView(viewID string) error {
	m.mu.Lock()
	view, ok := m.views[viewID]
	if ok {
		delete(m.mountBindings, mountBindingKey(view.viewID, view.rootID))
	}
	var secondaries []string
	for id, candidate := range m.views {
		if candidate.coreViewID == viewID && id != viewID {
			secondaries = append(secondaries, id)
		}
	}
	m.mu.Unlock()
	var releaseErrs []error
	for _, id := range secondaries {
		if err := m.ReleaseView(id); err != nil {
			releaseErrs = append(releaseErrs, err)
		}
	}
	if !ok {
		return errors.Join(releaseErrs...)
	}
	view.endStarts()
	view.mu.Lock()
	type repoLease struct {
		repo    *initializedRepo
		leaseID string
	}
	var leases []repoLease
	for _, r := range view.repos {
		if r != nil && r.leaseID != "" {
			leases = append(leases, repoLease{repo: r, leaseID: r.leaseID})
		}
	}
	view.mu.Unlock()
	for _, rl := range leases {
		if err := m.store.ReleaseLease(rl.leaseID); err != nil {
			releaseErrs = append(releaseErrs, err)
			continue
		}
		view.mu.Lock()
		if rl.repo.leaseID == rl.leaseID {
			rl.repo.leaseID = ""
		}
		view.mu.Unlock()
	}
	if len(releaseErrs) > 0 {
		return errors.Join(releaseErrs...)
	}
	unregisterActiveView(view)
	m.mu.Lock()
	if m.views[viewID] == view {
		delete(m.views, viewID)
	}
	// A later view of the same worker or folder keeps its entries.
	if m.viewsByWorker[view.workerID] == view {
		delete(m.viewsByWorker, view.workerID)
	}
	if m.viewsByWorktree[view.canonWorktreeDir] == view {
		delete(m.viewsByWorktree, view.canonWorktreeDir)
	}
	m.mu.Unlock()
	return nil
}

func getManagedView(m *Manager, viewID string) (*managedView, error) {
	m.mu.RLock()
	view, ok := m.views[viewID]
	m.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("privategit: unknown view %q", viewID)
	}
	return view, nil
}

func readyPrivateGitDir(ctx context.Context, m *Manager, viewID, repoRel string) (string, error) {
	view, err := getManagedView(m, viewID)
	if err != nil {
		return "", layeredfs.ErrGitPending
	}
	repoRel = cleanSlashRel(repoRel)
	gitDir, known, err := view.knownGitDir(m, repoRel)
	if known || err != nil {
		return gitDir, err
	}
	if err := startRepo(ctx, m, view, repoRel, startExisting); err != nil {
		return "", err
	}
	gitDir, known, err = view.knownGitDir(m, repoRel)
	if !known && err == nil {
		err = layeredfs.ErrGitPending
	}
	return gitDir, err
}

// knownGitDir answers from memory. A caller can hold the folder's own lock, so a start under way is
// pending for it and not waited for.
func (view *managedView) knownGitDir(m *Manager, repoRel string) (gitDir string, known bool, err error) {
	view.mu.Lock()
	defer view.mu.Unlock()
	if repo := view.repos[repoRel]; repo != nil {
		ready, err := readyRepo(m, repo)
		switch {
		case err != nil:
			return "", false, err
		case ready:
			return repo.privateGitDir, true, nil
		case repo.noSourceRepo:
			return "", false, ErrNoSourceRepository
		case repo.failure != nil:
			return "", false, repo.failure
		}
	}
	if _, hasStart := view.starts[repoRel]; hasStart || view.starts["."] != nil {
		return "", false, layeredfs.ErrGitPending
	}
	return "", false, nil
}

// forbiddenTargetDirs are the canonical folders of the store and of every other view.
func forbiddenTargetDirs(m *Manager, excludeViewID string) []string {
	out := []string{canonicalCleanPath(m.store.RootDir()), canonicalCleanPath(filepath.Join(m.cfg.BackingDir, "views"))}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for id, v := range m.views {
		if id != excludeViewID {
			out = append(out, v.canonWorktreeDir)
		}
	}
	return out
}
