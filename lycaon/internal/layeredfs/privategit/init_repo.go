package privategit

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/layeredfs"
)

type initializedRepo struct {
	repoRel        string
	worktreeDir    string
	privateGitDir  string
	leaseID        string
	initialHeadOID string
	initialRefs    map[string]string
	submoduleRels  []string
	metrics        InitMetrics
	noSourceRepo   bool
	// failure is why the last start failed.
	failure error
	// keptTips are the tips whose objects leaseID retains.
	keptTips []string
	// verified means this process established or checked the repository, so later Git access
	// trusts it without reading it again.
	verified bool
}

func initializePrivateRepo(
	ctx context.Context,
	mgr *Manager,
	view *managedView,
	repoRel string,
	targetWorktreeDir string,
) (*initializedRepo, error) {
	start := time.Now()
	forbidden := forbiddenTargetDirs(mgr, view.viewID)
	layout, err := resolveSourceRepoLayout(view.trunkDir, repoRel, view.authorizedGitDirs, forbidden)
	if err != nil {
		return nil, err
	}
	if !view.materialized {
		if vErr := verifyActiveMountedView(mgr, view, layout.worktreeDir, targetWorktreeDir); vErr != nil {
			return nil, fmt.Errorf("%w: %w", layeredfs.ErrGitPending, vErr)
		}
	}

	if err := writeRepoInitIntent(mgr, view.viewID, repoRel); err != nil {
		return nil, fmt.Errorf("%w: %w", layeredfs.ErrGitPending, err)
	}
	stageBase := filepath.Join(mgr.cfg.BackingDir, "views", view.viewID, "git-staging")
	if err := os.MkdirAll(stageBase, 0o755); err != nil {
		return nil, err
	}
	stageGitDir, err := os.MkdirTemp(stageBase, "repo-*")
	if err != nil {
		return nil, err
	}
	cleanupStage := func() {
		if root, rErr := os.OpenRoot(stageBase); rErr == nil {
			_ = root.RemoveAll(filepath.Base(stageGitDir))
			_ = root.Close()
		}
	}

	config, requirement := MountedWorktree, requireComplete
	if view.materialized {
		config, requirement = CopiedWorktree, allowIncomplete
	}
	attempts, err := captureSourceMetadata(ctx, mgr, layout, stageGitDir, config, requirement)
	if err != nil {
		cleanupStage()
		return nil, err
	}

	tipOIDs, initRefs, err := capturedTips(ctx, mgr.store, stageBase, stageGitDir)
	if err != nil {
		cleanupStage()
		return nil, fmt.Errorf("%w: %w", layeredfs.ErrGitPending, err)
	}
	if mgr.cfg.FailObjectImportHook != nil {
		if hErr := mgr.cfg.FailObjectImportHook(view.viewID, repoRel); hErr != nil {
			cleanupStage()
			return nil, fmt.Errorf("%w: %w", layeredfs.ErrGitPending, hErr)
		}
	}

	importMetrics, reachableOIDs, err := importRepositoryObjectsAuthorized(ctx, mgr.store, layout.authorizedObjects, tipOIDs)
	if err != nil {
		cleanupStage()
		return nil, fmt.Errorf("%w: %w", layeredfs.ErrGitPending, err)
	}

	leaseID, err := mgr.store.RetainForView(view.viewID+":"+repoRel, reachableOIDs)
	if err != nil {
		cleanupStage()
		return nil, err
	}

	altPath := filepath.Join(stageGitDir, "objects", "info", "alternates")
	if err := os.MkdirAll(filepath.Dir(altPath), 0o755); err != nil {
		_ = mgr.store.ReleaseLease(leaseID)
		cleanupStage()
		return nil, err
	}
	if err := os.WriteFile(altPath, []byte(mgr.store.ObjectsDir()+"\n"), 0o644); err != nil {
		_ = mgr.store.ReleaseLease(leaseID)
		cleanupStage()
		return nil, err
	}

	kernelMounted := !view.materialized && view.kernelMounted
	finalGitDir := filepath.Join(targetWorktreeDir, ".git")
	if kernelMounted {
		finalGitDir = privateGitDirUnder(mgr.cfg.BackingDir, view.viewID, repoRel)
	}
	destParentDir := filepath.Dir(finalGitDir)
	finalName := filepath.Base(finalGitDir)
	if err := os.MkdirAll(destParentDir, 0o755); err != nil {
		_ = mgr.store.ReleaseLease(leaseID)
		cleanupStage()
		return nil, err
	}
	destParentRoot, err := os.OpenRoot(destParentDir)
	if err != nil {
		_ = mgr.store.ReleaseLease(leaseID)
		cleanupStage()
		return nil, err
	}
	defer func() { _ = destParentRoot.Close() }()
	_ = destParentRoot.RemoveAll(finalName)
	if err := os.Rename(stageGitDir, finalGitDir); err != nil {
		_ = mgr.store.ReleaseLease(leaseID)
		cleanupStage()
		return nil, err
	}
	abortFinal := func(retErr error) (*initializedRepo, error) {
		_ = mgr.store.ReleaseLease(leaseID)
		_ = destParentRoot.RemoveAll(finalName)
		return nil, retErr
	}

	if layout.isLinkedWT && layout.worktreeName != "" {
		if err := setupPrivateLinkedWorktreeMetadata(finalGitDir, targetWorktreeDir, layout.worktreeName); err != nil {
			return abortFinal(fmt.Errorf("%w: %w", layeredfs.ErrGitPending, err))
		}
	}

	if !kernelMounted {
		if _, sErr := os.Stat(filepath.Join(finalGitDir, "index")); sErr == nil {
			uOut, uCode, uErr := gitexec.Run(ctx, targetWorktreeDir, []string{"update-index", "-q", "--refresh"}, gitexec.Opts{
				Profile: gitexec.ProfileHermetic,
			})
			if (uErr != nil && uCode != 1) || uCode >= 128 || uCode < 0 {
				return abortFinal(fmt.Errorf("%w: update-index refresh failed (exit %d): %w: %s", layeredfs.ErrGitPending, uCode, uErr, strings.TrimSpace(string(uOut))))
			}
		}
	}

	opened, err := openViewRepo(mgr, view, finalGitDir)
	if err != nil {
		return abortFinal(fmt.Errorf("%w: %w", layeredfs.ErrGitPending, err))
	}
	head, err := opened.head()
	opened.close()
	if err != nil {
		return abortFinal(fmt.Errorf("%w: %w", layeredfs.ErrGitPending, err))
	}

	importMetrics.Attempts = attempts
	importMetrics.Duration = time.Since(start)
	importMetrics.State = StateReady
	return &initializedRepo{
		repoRel:        repoRel,
		worktreeDir:    targetWorktreeDir,
		privateGitDir:  finalGitDir,
		leaseID:        leaseID,
		keptTips:       tipOIDs,
		initialHeadOID: head.oid,
		initialRefs:    initRefs,
		submoduleRels:  layout.submoduleRels,
		metrics:        importMetrics,
		verified:       true,
	}, nil
}

func isKernelMountedWorktree(worktreeDir string) bool {
	if strings.TrimSpace(worktreeDir) == "" {
		return false
	}
	wtInfo, err := os.Lstat(worktreeDir)
	if err != nil {
		return false
	}
	parentInfo, pErr := os.Lstat(filepath.Dir(worktreeDir))
	if pErr != nil {
		return false
	}
	wtDev := fileInfoToLowerEntry(wtInfo).Dev
	parentDev := fileInfoToLowerEntry(parentInfo).Dev
	return wtDev != 0 && parentDev != 0 && wtDev != parentDev
}

func sanitizeRepoKey(repoRel string) string {
	clean := cleanSlashRel(repoRel)
	if clean == "." || clean == "" {
		return "root"
	}
	return strings.ReplaceAll(clean, "/", "__")
}

func retainNewPrivateObjects(ctx context.Context, mgr *Manager, view *managedView, repoRel string) error {
	if mgr == nil || view == nil {
		return nil
	}
	repoRel = cleanSlashRel(repoRel)
	if mgr.cfg.FailObjectRetentionHook != nil {
		if hErr := mgr.cfg.FailObjectRetentionHook(view.viewID, repoRel); hErr != nil {
			return fmt.Errorf("%w: %w", ErrCorruptObjectStore, hErr)
		}
	}
	view.mu.Lock()
	repo := view.repos[repoRel]
	var kept []string
	if repo != nil && repo.leaseID != "" {
		kept = repo.keptTips
	}
	view.mu.Unlock()
	if repo == nil || repo.privateGitDir == "" {
		return nil
	}
	opened, err := openViewRepo(mgr, view, repo.privateGitDir)
	if err != nil {
		return because(CauseRepositoryUnreadable, err)
	}
	defer opened.close()
	tipOIDs, _, err := opened.tips(ctx, mgr.store.ObjectsDir())
	if err != nil {
		return err
	}
	if len(tipOIDs) == 0 || slices.Equal(tipOIDs, kept) {
		return nil
	}
	reachable, err := opened.retain(ctx, mgr.store, tipOIDs)
	if err != nil {
		return err
	}
	newLeaseID, err := mgr.store.RetainForView(view.viewID+":"+repoRel, reachable)
	if err != nil {
		return because(CauseStoreFailed, err)
	}
	if err := writeDurableRepoRecord(mgr, view, view.viewID, durableRepoRecord{
		RepoRel:        repoRel,
		Status:         repoStatusEstablished,
		PrivateGitDir:  repo.privateGitDir,
		LeaseID:        newLeaseID,
		InitialHeadOID: repo.initialHeadOID,
		InitialRefs:    repo.initialRefs,
	}); err != nil {
		_ = mgr.store.ReleaseLease(newLeaseID)
		return because(CauseStoreFailed, err)
	}
	view.mu.Lock()
	oldLease := repo.leaseID
	repo.leaseID, repo.keptTips = newLeaseID, tipOIDs
	view.mu.Unlock()
	if oldLease != "" && oldLease != newLeaseID {
		_ = mgr.store.ReleaseLease(oldLease)
	}
	return nil
}

const defaultCaptureAttempts = 4

// captureSourceMetadata copies the source repository's metadata into stageGitDir until one copy is
// coherent, and reports how many attempts that took.
func captureSourceMetadata(ctx context.Context, mgr *Manager, layout sourceRepoLayout, stageGitDir string, config WorktreeKind, requirement metadataRequirement) (int, error) {
	maxRetries := mgr.cfg.MaxCaptureRetries
	if maxRetries <= 0 {
		maxRetries = defaultCaptureAttempts
	}
	for attempt := 0; attempt < maxRetries; attempt++ {
		_ = os.RemoveAll(stageGitDir)
		if err := os.MkdirAll(stageGitDir, 0o755); err != nil {
			return attempt + 1, err
		}
		coherent, err := tryCaptureSourceMetadataOnce(ctx, layout, stageGitDir, config, requirement, attempt, mgr.cfg.CaptureAttemptHook)
		if err != nil {
			return attempt + 1, err
		}
		if coherent {
			return attempt + 1, nil
		}
	}
	return maxRetries, fmt.Errorf("%w: source git metadata changed during capture", layeredfs.ErrGitPending)
}
