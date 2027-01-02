package privategit

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

type startPurpose int

const (
	// startExisting checks a repository an earlier process made, and makes none.
	startExisting startPurpose = iota
	// startForFolder makes the repository for a request to the worker's folder. It does not repeat a
	// start that failed: one command sends many such requests, and each would do all the work again.
	startForFolder
	// startForHost makes the repository for an operation of the host, also after a failure.
	startForHost
)

// repoStart makes or checks one private repository. It works without view.mu: the folder's requests take
// that lock, and the work can read the folder. Everyone who needs the repository waits for the one start.
type repoStart struct {
	repoRel string
	makes   bool
	stop    context.CancelFunc
	done    chan struct{}
	err     error // Set before done closes.

	// view.mu guards these.
	waiting int
	stopped bool
}

// joinStart gives the start to wait for, or none when the repository's state is already known. Everyone
// who joins is counted until leaveStart.
func (view *managedView) joinStart(ctx context.Context, mgr *Manager, repoRel string, purpose startPurpose) (*repoStart, error) {
	_, hasSource := view.sourceRepository(repoRel)
	view.mu.Lock()
	defer view.mu.Unlock()
	known := view.repos[repoRel]
	if known != nil {
		switch ready, err := readyRepo(mgr, known); {
		case err != nil:
			view.repos[repoRel] = failedRepo(repoRel, known, err)
			return nil, err
		case ready:
			return nil, nil
		case known.noSourceRepo && purpose == startExisting:
			return nil, nil
		case known.noSourceRepo:
			return nil, ErrNoSourceRepository
		case known.failure != nil && purpose == startForFolder:
			return nil, known.failure
		}
	}
	start := view.startInTheWay(repoRel, hasSource)
	if start == nil {
		if view.released {
			return nil, fmt.Errorf("%w: the view is released", layeredfs.ErrGitPending)
		}
		start = beginStart(ctx, mgr, view, repoRel, purpose != startExisting)
		view.starts[repoRel] = start
	}
	start.waiting++
	return start, nil
}

// startInTheWay is the start to wait for first. The start of the root's repository also makes those of its
// submodules, so it excludes the start of any other repository the source has. view.mu is held.
func (view *managedView) startInTheWay(repoRel string, hasSource bool) *repoStart {
	if start := view.starts[repoRel]; start != nil {
		return start
	}
	if repoRel == "." {
		for _, start := range view.starts {
			return start
		}
	}
	if hasSource {
		return view.starts["."]
	}
	return nil
}

// sourceRepository reads what the source has as .git at repoRel.
func (view *managedView) sourceRepository(repoRel string) (os.FileInfo, bool) {
	info, err := os.Lstat(filepath.Join(view.trunkDir, filepath.FromSlash(repoRel), ".git"))
	return info, err == nil
}

// unprepared reports a repository nobody has asked for yet, or whose start is under way.
func (view *managedView) unprepared(repoRel string) bool {
	view.mu.Lock()
	defer view.mu.Unlock()
	repo := view.repos[repoRel]
	return repo == nil || !repo.verified && !repo.noSourceRepo && repo.failure == nil
}

// leaveStart stops a start nobody waits for any more.
func (view *managedView) leaveStart(start *repoStart) {
	view.mu.Lock()
	start.waiting--
	abandoned := start.waiting == 0
	start.stopped = start.stopped || abandoned
	view.mu.Unlock()
	if abandoned {
		start.stop()
		<-start.done
	}
}

// startRepo waits until repoRel is ready. Its start ends early only when all who wait for it have left.
func startRepo(ctx context.Context, mgr *Manager, view *managedView, repoRel string, purpose startPurpose) error {
	repoRel = cleanSlashRel(repoRel)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		start, err := view.joinStart(ctx, mgr, repoRel, purpose)
		if start == nil {
			return err
		}
		select {
		case <-start.done:
		case <-ctx.Done():
			view.leaveStart(start)
			return ctx.Err()
		}
		view.mu.Lock()
		stopped := start.stopped
		view.mu.Unlock()
		if start.repoRel == repoRel && start.makes == (purpose != startExisting) && !stopped {
			return start.err
		}
	}
}

func ensureViewRepoInitialized(ctx context.Context, mgr *Manager, view *managedView, repoRel string) error {
	return startRepo(ctx, mgr, view, repoRel, startForHost)
}

// endStarts stops the view's starts and what still keeps objects for them, and admits no other.
func (view *managedView) endStarts() {
	view.mu.Lock()
	view.released = true
	starts := slices.Collect(maps.Values(view.starts))
	for _, start := range starts {
		start.stopped = true
	}
	view.mu.Unlock()
	for _, start := range starts {
		start.stop()
		<-start.done
	}
	view.stopKeeping()
	view.keepers.Wait()
}

// beginStart runs a start that outlives the caller who asked first. view.mu is held.
func beginStart(ctx context.Context, mgr *Manager, view *managedView, repoRel string, makes bool) *repoStart {
	ctx, stop := context.WithCancel(context.WithoutCancel(ctx))
	start := &repoStart{repoRel: repoRel, makes: makes, stop: stop, done: make(chan struct{})}
	var known *initializedRepo
	if repo := view.repos[repoRel]; repo != nil {
		copied := *repo
		known = &copied
	}
	if makes {
		pending := initializedRepo{repoRel: repoRel}
		if known != nil {
			pending = *known
		}
		pending.failure, pending.metrics.State = nil, StatePending
		view.repos[repoRel] = &pending
	}
	go func() {
		defer close(start.done)
		defer stop()
		made, err := runStart(ctx, mgr, view, repoRel, known, makes)
		view.mu.Lock()
		defer view.mu.Unlock()
		if err != nil && made[repoRel] == nil {
			switch {
			case ctx.Err() == nil:
				made[repoRel] = failedRepo(repoRel, known, err)
			case known != nil:
				made[repoRel] = known
			default:
				delete(view.repos, repoRel)
			}
		}
		maps.Copy(view.repos, made)
		view.keepStarts(mgr, made)
		delete(view.starts, repoRel)
		start.err = err
	}()
	return start
}

// failedRepo keeps what is known of the repository, so a release still finds its lease.
func failedRepo(repoRel string, known *initializedRepo, failure error) *initializedRepo {
	failed := initializedRepo{repoRel: repoRel}
	if known != nil {
		failed = *known
	}
	failed.verified, failed.failure, failed.metrics.State = false, failure, StateFailed
	return &failed
}

// readyRepo reports whether this process made or checked the repository. After that only the store it
// borrows from must still be there.
func readyRepo(mgr *Manager, repo *initializedRepo) (bool, error) {
	if !repo.verified || repo.privateGitDir == "" {
		return false, nil
	}
	if _, err := os.Stat(mgr.store.ObjectsDir()); err != nil {
		return false, fmt.Errorf("%w: %w: retained object store unavailable: %w", layeredfs.ErrGitPending, ErrCorruptObjectStore, err)
	}
	return true, nil
}

// runStart gives the repositories it has made or checked, by path. Those it gives with an error are
// ready all the same.
func runStart(ctx context.Context, mgr *Manager, view *managedView, repoRel string, known *initializedRepo, makes bool) (map[string]*initializedRepo, error) {
	made := make(map[string]*initializedRepo)
	found, err := findEstablishedRepo(ctx, mgr, view, repoRel, known)
	if err != nil {
		return made, err
	}
	if found.repo != nil {
		made[repoRel] = found.repo
		return made, nil
	}
	if found.durable.Status == repoStatusNoSourceRepo {
		made[repoRel] = &initializedRepo{repoRel: repoRel, noSourceRepo: true}
	}
	if !makes {
		return made, nil
	}
	if made[repoRel] != nil {
		return made, ErrNoSourceRepository
	}
	failedBefore := known != nil && known.metrics.State == StateFailed || found.durable.Status == repoStatusFailed || found.hasPriorEvidence
	repo, err := initializePrivateRepo(ctx, mgr, view, repoRel, view.worktreeOf(repoRel))
	switch {
	case err == nil:
	case errors.Is(err, ErrNoSourceRepository) && !failedBefore:
		if wErr := writeDurableRepoRecord(mgr, view, view.viewID, durableRepoRecord{RepoRel: repoRel, Status: repoStatusNoSourceRepo}); wErr != nil {
			return made, wErr
		}
		made[repoRel] = &initializedRepo{repoRel: repoRel, noSourceRepo: true}
		return made, ErrNoSourceRepository
	case errors.Is(err, ErrNoSourceRepository):
		err = fmt.Errorf("%w: source repository missing after failed private git initialization for %q", layeredfs.ErrGitPending, repoRel)
		fallthrough
	default:
		return made, errors.Join(err, writeDurableRepoRecord(mgr, view, view.viewID, durableRepoRecord{RepoRel: repoRel, Status: repoStatusFailed}))
	}
	if err := recordMadeRepo(mgr, view, repo); err != nil {
		return made, err
	}
	made[repoRel] = repo
	if repoRel == "." {
		return made, startSubmodules(ctx, mgr, view, repo, made)
	}
	return made, nil
}

func (view *managedView) worktreeOf(repoRel string) string {
	if repoRel == "." {
		return view.worktreeDir
	}
	return filepath.Join(view.worktreeDir, filepath.FromSlash(repoRel))
}

// recordMadeRepo makes a new repository durable, or removes it.
func recordMadeRepo(mgr *Manager, view *managedView, repo *initializedRepo) error {
	if err := writeDurableRepoRecord(mgr, view, view.viewID, durableRepoRecord{
		RepoRel:        repo.repoRel,
		Status:         repoStatusEstablished,
		PrivateGitDir:  repo.privateGitDir,
		LeaseID:        repo.leaseID,
		InitialHeadOID: repo.initialHeadOID,
		InitialRefs:    repo.initialRefs,
	}); err != nil {
		_ = mgr.store.ReleaseLease(repo.leaseID)
		_ = os.RemoveAll(repo.privateGitDir)
		return err
	}
	removeRepoInitIntent(mgr, view.viewID, repo.repoRel)
	return nil
}

// startSubmodules makes the repositories of the submodules that have one.
func startSubmodules(ctx context.Context, mgr *Manager, view *managedView, parent *initializedRepo, made map[string]*initializedRepo) error {
	rels := parent.submoduleRels
	if view.materialized && len(rels) == 0 {
		rels = parseSubmodulePaths(filepath.Join(view.worktreeDir, ".gitmodules"))
	}
	for _, rel := range rels {
		repo, err := initializePrivateRepo(ctx, mgr, view, rel, view.worktreeOf(rel))
		if err != nil {
			continue
		}
		if err := recordMadeRepo(mgr, view, repo); err != nil {
			return err
		}
		made[rel] = repo
		_ = copyMetadataTree(repo.privateGitDir, filepath.Join(parent.privateGitDir, "modules", filepath.FromSlash(rel)))
	}
	return nil
}

// foundRepo is what a view has of one repository before a start decides anything. repo is set when the
// repository is ready.
type foundRepo struct {
	repo             *initializedRepo
	durable          durableRepoRecord
	hasPriorEvidence bool
}

// findEstablishedRepo looks for a repository that exists already, and checks it. Git reads it, so this
// runs once per process.
func findEstablishedRepo(ctx context.Context, mgr *Manager, view *managedView, repoRel string, known *initializedRepo) (foundRepo, error) {
	durable, hasDurable, err := readDurableRepoRecord(mgr, view, view.viewID, repoRel)
	if err != nil {
		return foundRepo{}, err
	}
	found := foundRepo{durable: durable}
	var priorGitDir string
	if !hasDurable {
		priorGitDir, found.hasPriorEvidence = discoverPriorPrivateStateEvidence(mgr, view, view.viewID, repoRel)
	}
	if (known == nil || known.privateGitDir == "") && durable.Status != repoStatusEstablished && priorGitDir == "" {
		return found, nil
	}
	gitDir, leaseID, headOID, project, err := verifyEstablishedPrivateRepo(ctx, mgr, view, view.viewID, repoRel, known, durable, hasDurable, priorGitDir)
	if err != nil {
		return foundRepo{}, err
	}
	if !hasDurable {
		if err := writeDurableRepoRecord(mgr, view, view.viewID, durableRepoRecord{
			RepoRel: repoRel, Status: repoStatusEstablished, PrivateGitDir: gitDir, LeaseID: leaseID, InitialHeadOID: headOID,
		}); err != nil {
			return foundRepo{}, err
		}
		removeRepoInitIntent(mgr, view.viewID, repoRel)
	}
	found.repo = &initializedRepo{
		repoRel: repoRel, worktreeDir: view.worktreeDir, privateGitDir: gitDir, leaseID: leaseID,
		initialHeadOID: headOID, initialRefs: durable.InitialRefs, metrics: InitMetrics{State: StateReady},
	}
	if known != nil && known.privateGitDir != "" {
		*found.repo = *known
	}
	found.repo.verified, found.repo.failure, found.repo.projectObjects = true, nil, project
	return found, nil
}
