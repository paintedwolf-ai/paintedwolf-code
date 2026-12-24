package privategit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/projectroot"
)

// InitRepo ensures the private Git repository for repoRel in viewID is initialized.
func (m *Manager) InitRepo(ctx context.Context, viewID, repoRel string) (InitMetrics, error) {
	view, err := getManagedView(m, viewID)
	if err != nil {
		return InitMetrics{}, err
	}
	if strings.TrimSpace(repoRel) == "" {
		repoRel = "."
	}
	if err := ensureViewRepoInitialized(ctx, m, view, repoRel); err != nil {
		return InitMetrics{}, err
	}
	if err := syncViewGitOverlay(view); err != nil {
		return InitMetrics{}, err
	}
	metrics, _ := m.RepoMetrics(viewID, repoRel)
	return metrics, nil
}

func syncViewGitOverlay(view *managedView) error {
	if view == nil || view.syncer == nil {
		return nil
	}
	type repoDir struct {
		repoRel string
		gitDir  string
	}
	view.mu.Lock()
	rootID := view.rootID
	var dirs []repoDir
	for rel, r := range view.repos {
		if r != nil && r.privateGitDir != "" {
			dirs = append(dirs, repoDir{repoRel: rel, gitDir: r.privateGitDir})
		}
	}
	view.mu.Unlock()
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].repoRel < dirs[j].repoRel })
	for _, d := range dirs {
		if err := view.syncer.SyncGitOverlayTo(rootID, d.repoRel, d.gitDir); err != nil {
			return err
		}
	}
	return nil
}

// repoLookup is what a view holds for one repository before initialization decides anything.
type repoLookup struct {
	gitDir           string
	established      bool
	durable          durableRepoRecord
	hasDurable       bool
	hasPriorEvidence bool
}

// establishedRepoLocked finds an established private repository and checks it once per process:
// every lookup inside .git reaches here, so after the first check only the store it borrows from must
// still be there. view.mu is held.
func establishedRepoLocked(mgr *Manager, view *managedView, repoRel string) (repoLookup, error) {
	existing := view.repos[repoRel]
	if existing != nil && existing.verified && existing.privateGitDir != "" {
		if _, err := os.Stat(mgr.store.ObjectsDir()); err != nil {
			existing.verified = false
			return repoLookup{}, fmt.Errorf("%w: %w: retained object store unavailable: %w", layeredfs.ErrGitPending, ErrCorruptObjectStore, err)
		}
		return repoLookup{gitDir: existing.privateGitDir, established: true}, nil
	}
	durable, hasDurable, err := readDurableRepoRecord(mgr, view, view.viewID, repoRel)
	if err != nil {
		return repoLookup{}, err
	}
	lookup := repoLookup{durable: durable, hasDurable: hasDurable}
	var priorGitDir string
	if !hasDurable {
		priorGitDir, lookup.hasPriorEvidence = discoverPriorPrivateStateEvidence(mgr, view, view.viewID, repoRel)
	}
	if (existing == nil || existing.privateGitDir == "") && (!hasDurable || durable.Status != repoStatusEstablished) && priorGitDir == "" {
		return lookup, nil
	}
	gitDir, leaseID, headOID, err := verifyEstablishedPrivateRepo(mgr, view, view.viewID, repoRel, existing, durable, hasDurable, priorGitDir)
	if err != nil {
		return repoLookup{}, err
	}
	if !hasDurable {
		if err := writeDurableRepoRecord(mgr, view, view.viewID, durableRepoRecord{
			RepoRel: repoRel, Status: repoStatusEstablished, PrivateGitDir: gitDir, LeaseID: leaseID, InitialHeadOID: headOID,
		}); err != nil {
			return repoLookup{}, err
		}
		removeRepoInitIntent(mgr, view.viewID, repoRel)
	}
	if existing == nil || existing.privateGitDir == "" {
		view.repos[repoRel] = &initializedRepo{
			repoRel: repoRel, worktreeDir: view.worktreeDir, privateGitDir: gitDir, leaseID: leaseID,
			initialHeadOID: headOID, metrics: InitMetrics{State: StateReady}, verified: true,
		}
	} else {
		existing.verified = true
	}
	lookup.gitDir, lookup.established = gitDir, true
	return lookup, nil
}

func ensureViewRepoInitialized(
	ctx context.Context,
	mgr *Manager,
	view *managedView,
	repoRel string,
) error {
	repoRel = cleanSlashRel(repoRel)
	view.mu.Lock()
	defer view.mu.Unlock()

	existing := view.repos[repoRel]
	lookup, err := establishedRepoLocked(mgr, view, repoRel) //nolint:contextcheck // The repository check runs once per process and is not this call's work.
	if err != nil {
		view.repos[repoRel] = &initializedRepo{repoRel: repoRel, metrics: InitMetrics{State: StateFailed}}
		return err
	}
	if lookup.established {
		return nil
	}
	durable, hasDurable, hasPriorEvidence := lookup.durable, lookup.hasDurable, lookup.hasPriorEvidence

	if (existing != nil && existing.noSourceRepo) || (hasDurable && durable.Status == repoStatusNoSourceRepo) {
		view.repos[repoRel] = &initializedRepo{repoRel: repoRel, noSourceRepo: true}
		return ErrNoSourceRepository
	}

	hadPriorFailure := (existing != nil && existing.metrics.State == StateFailed) || (hasDurable && durable.Status == repoStatusFailed) || hasPriorEvidence
	view.repos[repoRel] = &initializedRepo{repoRel: repoRel, metrics: InitMetrics{State: StatePending}}

	targetWT := view.worktreeDir
	if repoRel != "." {
		targetWT = filepath.Join(view.worktreeDir, filepath.FromSlash(repoRel))
	}

	repo, err := initializePrivateRepo(ctx, mgr, view, repoRel, targetWT)
	if err != nil {
		if errors.Is(err, ErrNoSourceRepository) && !hadPriorFailure {
			if wErr := writeDurableRepoRecord(mgr, view, view.viewID, durableRepoRecord{
				RepoRel: repoRel,
				Status:  repoStatusNoSourceRepo,
			}); wErr != nil {
				view.repos[repoRel] = &initializedRepo{repoRel: repoRel, metrics: InitMetrics{State: StateFailed}}
				return wErr
			}
			view.repos[repoRel] = &initializedRepo{repoRel: repoRel, noSourceRepo: true}
			return ErrNoSourceRepository
		}
		view.repos[repoRel] = &initializedRepo{repoRel: repoRel, metrics: InitMetrics{State: StateFailed}}
		if errors.Is(err, ErrNoSourceRepository) {
			err = fmt.Errorf("%w: source repository missing after failed private git initialization for %q", layeredfs.ErrGitPending, repoRel)
		}
		if wErr := writeDurableRepoRecord(mgr, view, view.viewID, durableRepoRecord{
			RepoRel: repoRel,
			Status:  repoStatusFailed,
		}); wErr != nil {
			return errors.Join(err, wErr)
		}
		return err
	}
	if wErr := writeDurableRepoRecord(mgr, view, view.viewID, durableRepoRecord{
		RepoRel:        repoRel,
		Status:         repoStatusEstablished,
		PrivateGitDir:  repo.privateGitDir,
		LeaseID:        repo.leaseID,
		InitialHeadOID: repo.initialHeadOID,
	}); wErr != nil {
		_ = mgr.store.ReleaseLease(repo.leaseID)
		_ = os.RemoveAll(repo.privateGitDir)
		view.repos[repoRel] = &initializedRepo{repoRel: repoRel, metrics: InitMetrics{State: StateFailed}}
		return wErr
	}
	removeRepoInitIntent(mgr, view.viewID, repoRel)
	view.repos[repoRel] = repo

	if repoRel == "." {
		subRels := repo.submoduleRels
		if view.materialized && len(subRels) == 0 {
			subRels = parseSubmodulePaths(filepath.Join(targetWT, ".gitmodules"))
		}
		for _, subRel := range subRels {
			subWT := filepath.Join(view.worktreeDir, filepath.FromSlash(subRel))
			subRepo, sErr := initializePrivateRepo(ctx, mgr, view, subRel, subWT)
			if sErr == nil {
				if wErr := writeDurableRepoRecord(mgr, view, view.viewID, durableRepoRecord{
					RepoRel:        subRel,
					Status:         repoStatusEstablished,
					PrivateGitDir:  subRepo.privateGitDir,
					LeaseID:        subRepo.leaseID,
					InitialHeadOID: subRepo.initialHeadOID,
				}); wErr != nil {
					_ = mgr.store.ReleaseLease(subRepo.leaseID)
					_ = os.RemoveAll(subRepo.privateGitDir)
					return wErr
				}
				removeRepoInitIntent(mgr, view.viewID, subRel)
				view.repos[subRel] = subRepo
				modDst := filepath.Join(repo.privateGitDir, "modules", filepath.FromSlash(subRel))
				_ = copyMetadataTree(subRepo.privateGitDir, modDst)
			}
		}
	}
	return nil
}

func retainAdoptedMaterializedRepo(ctx context.Context, m *Manager, viewID, repoRel, finalGitDir string) (string, map[string]string, error) {
	tipOIDs, initialRefs, err := collectCapturedRefAndIndexOIDs(ctx, finalGitDir)
	if err != nil {
		return "", nil, err
	}
	_, reachable, err := m.store.ImportRepositoryObjects(ctx, objectDirsForPrivateGitDir(finalGitDir, m.store.ObjectsDir()), tipOIDs)
	if err != nil {
		return "", nil, err
	}
	leaseID, err := m.store.RetainForView(viewID+":"+repoRel, reachable)
	if err != nil {
		return "", nil, err
	}
	return leaseID, initialRefs, nil
}

// AdoptMaterializedView installs repositories a materialized seed already prepared as each worktree's
// .git and manages the view. The seed's own lease keeps retaining their base objects until it settles.
func (m *Manager) AdoptMaterializedView(ctx context.Context, b MaterializedViewBinding) error {
	if b.ViewID == "" || b.TrunkDir == "" || b.WorktreeDir == "" {
		return fmt.Errorf("privategit: ViewID, TrunkDir, and WorktreeDir are required")
	}
	absTrunk, err := filepath.Abs(b.TrunkDir)
	if err != nil {
		return err
	}
	absWorktree, err := filepath.Abs(b.WorktreeDir)
	if err != nil {
		return err
	}
	if b.RootID == "" {
		b.RootID = projectroot.SingleRootID
	}
	view := &managedView{
		viewID: b.ViewID, workerID: b.WorkerID, rootID: b.RootID, coreViewID: b.CoreViewID,
		trunkDir: absTrunk, worktreeDir: absWorktree, canonWorktreeDir: canonicalCleanPath(absWorktree),
		materialized: true, core: b.Core, syncer: b.Core,
		accessOrigin: OriginFilesystem, repos: make(map[string]*initializedRepo, len(b.Repos)),
	}
	for _, seeded := range b.Repos {
		repoRel := cleanSlashRel(seeded.RepoRel)
		target := absWorktree
		if repoRel != "." {
			target = filepath.Join(absWorktree, filepath.FromSlash(repoRel))
		}
		finalGitDir := filepath.Join(target, ".git")
		if err := os.Rename(seeded.PrivateGitDir, finalGitDir); err != nil {
			return fmt.Errorf("privategit: install seeded repository %q: %w", repoRel, err)
		}
		if _, sErr := os.Stat(filepath.Join(finalGitDir, "index")); sErr == nil {
			out, code, rErr := gitexec.Run(ctx, target, []string{"update-index", "-q", "--refresh"}, gitexec.Opts{Profile: gitexec.ProfileHermetic})
			if (rErr != nil && code != 1) || code >= 128 || code < 0 {
				return fmt.Errorf("privategit: refresh seeded index (exit %d): %w: %s", code, rErr, strings.TrimSpace(string(out)))
			}
		}
		leaseID, initialRefs, err := retainAdoptedMaterializedRepo(ctx, m, b.ViewID, repoRel, finalGitDir)
		if err != nil {
			return err
		}
		var initialHead string
		if out, code, hErr := gitexec.Run(ctx, target, []string{"rev-parse", "--verify", "HEAD"}, gitexec.Opts{Profile: gitexec.ProfileHermetic}); hErr == nil && code == 0 {
			initialHead = strings.TrimSpace(string(out))
		}
		metrics := seeded.Metrics
		metrics.State = StateReady
		if err := writeDurableRepoRecord(m, view, b.ViewID, durableRepoRecord{
			RepoRel:        repoRel,
			Status:         repoStatusEstablished,
			PrivateGitDir:  finalGitDir,
			LeaseID:        leaseID,
			InitialHeadOID: initialHead,
		}); err != nil {
			_ = m.store.ReleaseLease(leaseID)
			return err
		}
		view.repos[repoRel] = &initializedRepo{
			repoRel: repoRel, worktreeDir: target, privateGitDir: finalGitDir, leaseID: leaseID,
			initialHeadOID: initialHead, initialRefs: initialRefs, metrics: metrics,
		}
	}
	for _, at := range b.Installed {
		repoRel := cleanSlashRel(at.RepoRel)
		target := absWorktree
		if repoRel != "." {
			target = filepath.Join(absWorktree, filepath.FromSlash(repoRel))
		}
		finalGitDir := filepath.Join(target, ".git")
		leaseID, _, err := retainAdoptedMaterializedRepo(ctx, m, b.ViewID, repoRel, finalGitDir)
		if err != nil {
			return err
		}
		if err := writeDurableRepoRecord(m, view, b.ViewID, durableRepoRecord{
			RepoRel:        repoRel,
			Status:         repoStatusEstablished,
			PrivateGitDir:  finalGitDir,
			LeaseID:        leaseID,
			InitialHeadOID: at.InitialHead,
		}); err != nil {
			_ = m.store.ReleaseLease(leaseID)
			return err
		}
		view.repos[repoRel] = &initializedRepo{
			repoRel: repoRel, worktreeDir: target, privateGitDir: finalGitDir, leaseID: leaseID,
			initialHeadOID: at.InitialHead, initialRefs: at.InitialRefs, metrics: at.Metrics,
		}
	}
	registerManagedView(m, view)
	return nil
}

// MaterializedReposOf reports the repositories of a materialized view in a form a later process can
// adopt again without losing what they started from.
func (m *Manager) MaterializedReposOf(viewID string) []MaterializedRepoAt {
	view, err := getManagedView(m, viewID)
	if err != nil {
		return nil
	}
	view.mu.Lock()
	defer view.mu.Unlock()
	out := make([]MaterializedRepoAt, 0, len(view.repos))
	for repoRel, repo := range view.repos {
		out = append(out, MaterializedRepoAt{
			RepoRel: repoRel, InitialHead: repo.initialHeadOID, InitialRefs: repo.initialRefs, Metrics: repo.metrics,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RepoRel < out[j].RepoRel })
	return out
}
