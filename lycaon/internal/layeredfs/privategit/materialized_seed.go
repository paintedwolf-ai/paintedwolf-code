package privategit

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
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

// retainAdoptedMaterializedRepo keeps what an adopted repository names. borrowed are the stores its
// seed borrows from, as the host prepared them; an installed repository borrows from this store only.
func retainAdoptedMaterializedRepo(ctx context.Context, m *Manager, view *managedView, repoRel, finalGitDir string, borrowed ...string) (leaseID, headOID string, initialRefs map[string]string, err error) {
	opened, err := openViewRepo(m, view, finalGitDir)
	if err != nil {
		return "", "", nil, err
	}
	defer opened.close()
	tipOIDs, initialRefs, err := opened.tips(ctx, m.store.ObjectsDir())
	if err != nil {
		return "", "", nil, err
	}
	reachable, err := opened.retain(ctx, m.store, tipOIDs, borrowed...)
	if err != nil {
		return "", "", nil, err
	}
	head, err := opened.head()
	if err != nil {
		return "", "", nil, err
	}
	leaseID, err = m.store.RetainForView(view.viewID+":"+repoRel, reachable)
	if err != nil {
		return "", "", nil, err
	}
	return leaseID, head.oid, initialRefs, nil
}

// AdoptMaterializedView installs repositories a materialized seed already prepared as each worktree's
// .git and manages the view. The seed's own lease keeps retaining their base objects until it settles.
func (m *Manager) AdoptMaterializedView(ctx context.Context, b MaterializedViewBinding) (err error) {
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
		viewID: b.ViewID, workerID: b.WorkerID, rootID: b.RootID, coreViewID: b.CoreViewID, branchDir: strings.TrimSpace(b.BranchDir),
		trunkDir: absTrunk, worktreeDir: absWorktree, canonWorktreeDir: canonicalCleanPath(absWorktree),
		materialized: true, core: b.Core, syncer: b.Core,
		accessOrigin: OriginFilesystem, repos: make(map[string]*initializedRepo, len(b.Repos)),
	}
	// Until registration, ReleaseView cannot see any of these leases.
	defer func() {
		if err != nil {
			for _, repo := range view.repos {
				err = errors.Join(err, m.store.ReleaseLease(repo.leaseID))
			}
		}
	}()
	for _, seeded := range b.Repos {
		repoRel := cleanSlashRel(seeded.RepoRel)
		target := absWorktree
		if repoRel != "." {
			target = filepath.Join(absWorktree, filepath.FromSlash(repoRel))
		}
		finalGitDir := filepath.Join(target, ".git")
		borrowed, err := seedAlternates(seeded.PrivateGitDir)
		if err != nil {
			return fmt.Errorf("privategit: read seeded repository %q: %w", repoRel, err)
		}
		if err := os.Rename(seeded.PrivateGitDir, finalGitDir); err != nil {
			return fmt.Errorf("privategit: install seeded repository %q: %w", repoRel, err)
		}
		if _, sErr := os.Stat(filepath.Join(finalGitDir, "index")); sErr == nil {
			out, code, rErr := gitexec.Run(ctx, target, []string{"update-index", "-q", "--refresh"}, gitexec.Opts{Profile: gitexec.ProfileHermetic})
			if (rErr != nil && code != 1) || code >= 128 || code < 0 {
				return fmt.Errorf("privategit: refresh seeded index (exit %d): %w: %s", code, rErr, strings.TrimSpace(string(out)))
			}
		}
		leaseID, initialHead, initialRefs, err := retainAdoptedMaterializedRepo(ctx, m, view, repoRel, finalGitDir, borrowed...)
		if err != nil {
			return err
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
			return errors.Join(err, m.store.ReleaseLease(leaseID))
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
		leaseID, _, _, err := retainAdoptedMaterializedRepo(ctx, m, view, repoRel, finalGitDir)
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
			return errors.Join(err, m.store.ReleaseLease(leaseID))
		}
		view.repos[repoRel] = &initializedRepo{
			repoRel: repoRel, worktreeDir: target, privateGitDir: finalGitDir, leaseID: leaseID,
			initialHeadOID: at.InitialHead, initialRefs: at.InitialRefs, metrics: at.Metrics,
		}
	}
	registerManagedView(m, view)
	return nil
}

// MaterializedBinding returns the installed identities and starting refs
// a later process needs to adopt the same worktree.
func (m *Manager) MaterializedBinding(viewID string) (MaterializedViewBinding, error) {
	view, err := getManagedView(m, viewID)
	if err != nil {
		return MaterializedViewBinding{}, err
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
	return MaterializedViewBinding{
		ViewID: view.viewID, WorkerID: view.workerID, RootID: view.rootID, CoreViewID: view.coreViewID,
		TrunkDir: view.trunkDir, WorktreeDir: view.worktreeDir, Installed: out,
	}, nil
}

// InitializeMaterializedSeed discovers repositories during materialized fallback seed
// traversal, skips raw source .git metadata, registers pre-existing working-tree bases,
// and installs complete private .git repositories before workspace readiness.
func (m *Manager) InitializeMaterializedSeed(
	ctx context.Context,
	cfg MaterializedSeedConfig,
) (*MaterializedSeedResult, error) {
	return initializeMaterializedSeed(ctx, m, cfg)
}

func initializeMaterializedSeed(
	ctx context.Context,
	m *Manager,
	cfg MaterializedSeedConfig,
) (*MaterializedSeedResult, error) {
	if cfg.ViewID == "" || cfg.TrunkDir == "" || cfg.TargetDir == "" {
		return nil, fmt.Errorf("privategit: ViewID, TrunkDir, and TargetDir are required")
	}
	if cfg.WorkerID == "" {
		cfg.WorkerID = cfg.ViewID
	}
	absTrunk, err := filepath.Abs(cfg.TrunkDir)
	if err != nil {
		return nil, err
	}
	absTarget, err := filepath.Abs(cfg.TargetDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(absTarget, 0o755); err != nil {
		return nil, err
	}

	var entriesSeeded, bytesSeeded int64
	discoveredRepos := make(map[string]struct{})

	walkErr := filepath.WalkDir(absTrunk, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if cErr := ctx.Err(); cErr != nil {
			return cErr
		}
		rel, rErr := filepath.Rel(absTrunk, path)
		if rErr != nil {
			return rErr
		}
		if rel == "." {
			return nil
		}
		slashRel := filepath.ToSlash(rel)
		if d.Name() == ".git" {
			repoRel := cleanSlashRel(filepath.ToSlash(filepath.Dir(rel)))
			discoveredRepos[repoRel] = struct{}{}
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}

		entriesSeeded++
		if cfg.Limits.MaxEntries > 0 && entriesSeeded > cfg.Limits.MaxEntries {
			return ErrSeedLimitExceeded
		}

		dstPath := filepath.Join(absTarget, rel)
		info, iErr := d.Info()
		if iErr != nil {
			return iErr
		}

		if d.Type()&fs.ModeSymlink != 0 {
			link, lErr := os.Readlink(path)
			if lErr != nil {
				return lErr
			}
			_ = os.Remove(dstPath)
			if err := os.Symlink(link, dstPath); err != nil {
				return err
			}
			return registerSeedBaseIfCore(cfg.Core, slashRel, layeredfs.EntrySymlink, info.Mode(), 0, info.ModTime(), "", link)
		}
		if d.IsDir() {
			if err := os.MkdirAll(dstPath, info.Mode().Perm()|0o700); err != nil {
				return err
			}
			return registerSeedBaseIfCore(cfg.Core, slashRel, layeredfs.EntryDirectory, info.Mode(), 0, info.ModTime(), "", "")
		}

		bytesSeeded += info.Size()
		if cfg.Limits.MaxBytes > 0 && bytesSeeded > cfg.Limits.MaxBytes {
			return ErrSeedLimitExceeded
		}
		sha, cErr := copyAndHashWorkingFile(path, dstPath, info.Mode())
		if cErr != nil {
			return cErr
		}
		return registerSeedBaseIfCore(cfg.Core, slashRel, layeredfs.EntryRegular, info.Mode(), info.Size(), info.ModTime(), sha, "")
	})
	if walkErr != nil {
		return nil, walkErr
	}

	viewBacking := filepath.Join(m.cfg.BackingDir, "views", cfg.ViewID)
	if err := os.MkdirAll(viewBacking, 0o755); err != nil {
		return nil, err
	}
	view := &managedView{
		viewID:            cfg.ViewID,
		workerID:          cfg.WorkerID,
		rootID:            projectroot.SingleRootID,
		trunkDir:          absTrunk,
		worktreeDir:       absTarget,
		canonWorktreeDir:  canonicalCleanPath(absTarget),
		materialized:      true,
		core:              cfg.Core,
		syncer:            cfg.Core,
		authorizedGitDirs: append([]string(nil), cfg.AuthorizedGitDirs...),
		accessOrigin:      OriginFilesystem,
		repos:             make(map[string]*initializedRepo),
	}
	registerManagedView(m, view)

	if cfg.Core != nil {
		_ = cfg.Core.RegisterLowerProvider(projectroot.SingleRootID, &gitAwareLowerProvider{
			mgr:      m,
			viewID:   cfg.ViewID,
			rootID:   projectroot.SingleRootID,
			trunkDir: absTarget,
		})
	}

	var repoList []string
	for r := range discoveredRepos {
		repoList = append(repoList, r)
	}
	sort.Strings(repoList)

	metricsMap := make(map[string]InitMetrics, len(repoList))
	for _, repoRel := range repoList {
		if err := ensureViewRepoInitialized(ctx, m, view, repoRel); err != nil {
			_ = m.ReleaseView(cfg.ViewID)
			return nil, err
		}
		view.mu.Lock()
		if r := view.repos[repoRel]; r != nil {
			metricsMap[repoRel] = r.metrics
		}
		view.mu.Unlock()
	}

	return &MaterializedSeedResult{
		EntriesSeeded: entriesSeeded,
		BytesSeeded:   bytesSeeded,
		Repositories:  repoList,
		RepoMetrics:   metricsMap,
	}, nil
}
