package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/claim"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
)

// BranchUsesCheckpoints reports that a branch's result is captured by checkpoint, so its claim records
// no baseline: a mounted view from its journal, a materialized one from its stat manifest. A branch
// selected by this rule says so in its metadata; one from an earlier format keeps its baseline.
func BranchUsesCheckpoints(branchRoot string) (bool, error) {
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(branchRoot))
	if err != nil {
		return false, err
	}
	state := meta.folderState()
	if !state.finished() {
		return false, ErrBranchRetained
	}
	if state == folderMounted || meta.RequiresCopyBase() {
		return true, nil
	}
	return adapter.HasStatManifest(enginepaths.StatManifestForBranchRoot(branchRoot))
}

func branchTargetDirs(branchRoot string, grants []adapter.RootGrant) (map[string]string, error) {
	targets := make(map[string]string, len(grants))
	for _, g := range grants {
		if len(grants) == 1 {
			targets[g.RootID] = branchRoot
			continue
		}
		dir, err := projectroot.BranchDirForID(g.RootID)
		if err != nil {
			return nil, err
		}
		targets[g.RootID] = filepath.Join(branchRoot, dir)
	}
	return targets, nil
}

func primarySourcePath(sources []projectroot.RootRef) string {
	for _, s := range sources {
		if s.IsPrimary {
			return s.Path
		}
	}
	return sources[0].Path
}

func preparationStrategy(facts adapter.SelectionFacts) ProvisionStrategy {
	if facts.CloneAvailable {
		return ProvisionDirectCoW
	}
	return ProvisionDirectCopy
}

// prepareMaterializedWorkspaceView claims the worker's one view across its roots. The cost is declared
// before the first file moves, and cancellation is honored throughout.
func (m *Manager) prepareMaterializedWorkspaceView(ctx context.Context, binding *Binding, sources []projectroot.RootRef, choice WorkspaceStrategySelection, parents recovery.StackedParents) (*adapter.PreparedView, *claim.ClaimedView, error) {
	services, err := m.layered() //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
	if err != nil {
		return nil, nil, err
	}
	grants := grantsForSources(sources)
	targetDirs, err := branchTargetDirs(binding.Root, grants)
	if err != nil {
		return nil, nil, err
	}
	projKey := enginepaths.ProjectKey(primarySourcePath(sources))
	projectID := workspaceProjectFromContext(ctx, projKey)
	metaDir := enginepaths.MetaDirForBranchRoot(binding.Root)
	_, hints, _ := workspaceSelectionFromContext(ctx)

	base := PreparationProgress{
		Strategy: preparationStrategy(choice.Selection), Stage: "snapshotting_branch",
		TotalBytes: 2 * choice.Selection.DeclaredCost.UncloneableBytes,
	}
	reportPreparation(ctx, base)
	cv, snap, err := services.coordinator.ClaimSelectedView(ctx, claim.ClaimRequest{
		HiddenPaths: m.placement.hiddenEnginePaths(),
		HiddenNames: m.placement.hiddenEngineNames(),
		Identity:    claim.ClaimIdentity{WorkerID: binding.ID, ProjectID: projectID, ViewID: binding.ID, SourceGeneration: 1},
		Storage: claim.ClaimStorage{
			RuntimeDir:     workerRuntimeDir(m.placement.branchRoot, binding.Root),
			BackingDir:     filepath.Join(metaDir, enginepaths.WorkerBacking.Name()),
			MetadataPath:   filepath.Join(metaDir, enginepaths.WorkerView.Name()),
			BranchDir:      binding.Root,
			TargetRootDirs: targetDirs,
		},
		Grants: grants, FocusPathHints: hints, SelectionFacts: choice.Selection,
		ParentLayers:        parents.Layers,
		ParentCheckpointIDs: parents.CheckpointIDs,
		Materialization: claim.ClaimMaterialization{
			PristineDir:      enginepaths.PristineTreeForBranchRoot(binding.Root),
			StatManifestPath: enginepaths.StatManifestForBranchRoot(binding.Root),
			CopyBudget:       choice.CopyBudget,
			GitObjectStore:   services.privateGit.Store(),
			CloneFile:        m.placement.filesystem.CloneFile,
			Progress: func(p adapter.MaterializeProgress) {
				progress := base
				progress.Files, progress.Bytes = p.Entries, p.LogicalBytes
				reportPreparation(ctx, progress)
			},
		},
		Hooks: claim.ClaimHooks{Retention: services.retention, PrivateGit: services.privateGit},
	}, choice.Adapter, choice.Probe)
	if err != nil {
		var overrun *adapter.BudgetOverrunError
		if !errors.As(err, &overrun) {
			recordBranchClaimState(binding.Root, nil, snap, nil)
		}
		return nil, nil, err
	}
	if err := adapter.BindCopiedGit(ctx, services.privateGit, cv.Prepared, binding.ID, binding.Root); err != nil {
		return nil, nil, errors.Join(err, rollBackClaim(ctx, services, binding.ID, binding.ID))
	}
	if err := recordMaterializedGit(services, cv.Prepared, binding.ID, binding.Root); err != nil {
		return nil, nil, errors.Join(err, rollBackClaim(ctx, services, binding.ID, binding.ID))
	}
	layered, err := bindMaterializedPublisher(cv, projectID, services)
	if err != nil {
		return nil, nil, errors.Join(err, rollBackClaim(ctx, services, binding.ID, binding.ID))
	}
	recordBranchClaimState(binding.Root, cv, snap, layered)
	return cv.Prepared, cv, nil
}

// bindMaterializedPublisher gives a materialized view what completion and explicit capture need. It
// registers no consumer Engine: the working tree is the view, so every reader already sees it.
func bindMaterializedPublisher(cv *claim.ClaimedView, projectID string, services *layeredServices) (*branchLayeredView, error) {
	prepared := cv.Prepared
	err := services.recovery.AdoptMaterializedView(recovery.RecordedView{
		WorkerID: cv.Identity.WorkerID, ViewID: prepared.ViewID, TaskID: cv.Identity.WorkerID, ProjectID: projectID, AdapterID: cv.Adapter.ID(),
	})
	if err != nil {
		return nil, err
	}
	publisher, err := newViewPublisher(cv, services.recovery.CheckpointStore(), services, viewRootSpecs(prepared))
	if err != nil {
		return nil, err
	}
	return &branchLayeredView{publisher: publisher, services: services, workerID: cv.Identity.WorkerID, viewID: prepared.ViewID}, nil
}

func viewRootSpecs(prepared *adapter.PreparedView) []layeredfs.RootSpec {
	roots := make([]layeredfs.RootSpec, 0, len(prepared.Roots))
	for _, r := range prepared.Roots {
		roots = append(roots, layeredfs.RootSpec{ID: r.RootID, Label: r.Label, TrunkPath: r.SourcePath, Subroot: r.Subroot, IsPrimary: r.IsPrimary})
	}
	return roots
}

func newViewPublisher(cv *claim.ClaimedView, store *checkpoint.Store, services *layeredServices, roots []layeredfs.RootSpec) (*checkpoint.Publisher, error) {
	prepared := cv.Prepared
	return checkpoint.NewPublisher(checkpoint.PublisherConfig{
		Core: prepared.Core, Store: store, WorkerID: cv.Identity.WorkerID, TaskID: cv.Identity.WorkerID,
		ProjectID: cv.Identity.ProjectID, SourceGeneration: fmt.Sprint(cv.Identity.SourceGeneration), SelectedRoots: roots,
		ParentCheckpoints: cv.Metadata.Checkpoints.ParentCheckpointIDs,
		Callbacks: checkpoint.BarrierCallbacks{
			AcquireAdapterBarrier: func(ctx context.Context) (layeredfs.BarrierToken, func() error, error) {
				return cv.Adapter.CheckpointBarrier(ctx, prepared.ViewID)
			},
			CommitRetention: func(ctx context.Context, checkpointID string, blobs, gitObjects []string) error {
				return services.recovery.CommitCheckpointRetention(ctx, cv.Identity.WorkerID, checkpointID, blobs, gitObjects, cv.Metadata.Checkpoints.ParentCheckpointIDs)
			},
		},
	})
}

// settleMaterializedBranchView releases a materialized view. Nothing else holds its state, so there
// are no recorded writers or mount to settle first.
func settleMaterializedBranchView(ctx context.Context, view *branchLayeredView) error {
	receipt, err := view.release(ctx)
	if err != nil {
		return err
	}
	return view.services.recovery.ForgetReleasedView(view.workerID, receipt)
}

func (m *Manager) settleMaterializedRuntime(ctx context.Context, branchRoot string) error {
	clean := filepath.Clean(branchRoot)
	leave, err := holdFolder(ctx, clean, soleUse)
	if err != nil {
		return err
	}
	defer leave()
	branchClaimsMu.RLock()
	rec := branchClaimStates[clean]
	branchClaimsMu.RUnlock()
	if rec.layered != nil && rec.layered.engine == nil {
		if err := settleMaterializedBranchView(ctx, rec.layered); err != nil {
			return err
		}
	}
	m.views.forget(clean)
	releaseBranchClaimState(clean)
	if meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(clean)); err == nil && meta.folderState() == folderMaterialized {
		if manifest, mErr := adapter.HasStatManifest(enginepaths.StatManifestForBranchRoot(clean)); mErr == nil && manifest {
			m.offerMaterializedBranch(clean, BranchName(clean), meta)
		}
	}
	return nil
}

func isMaterializedBranch(branchRoot string) bool {
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(branchRoot))
	return err == nil && meta.folderState() == folderMaterialized
}

const materializedGitFormat = 1

type materializedGitRecord struct {
	Format int                   `json:"format"`
	Views  []materializedGitView `json:"views"`
}

type materializedGitView struct {
	ViewID      string                          `json:"view_id"`
	WorkerID    string                          `json:"worker_id"`
	CoreViewID  string                          `json:"core_view_id,omitempty"`
	RootID      string                          `json:"root_id"`
	TrunkDir    string                          `json:"trunk_dir"`
	WorktreeDir string                          `json:"worktree_dir"`
	WorktreeRel string                          `json:"worktree_rel,omitempty"`
	BranchDir   string                          `json:"branch_dir,omitempty"`
	Repos       []privategit.MaterializedRepoAt `json:"repos,omitempty"`
}

func materializedGitRecordPath(branchRoot string) string {
	return filepath.Join(enginepaths.MetaDirForBranchRoot(branchRoot), enginepaths.WorkerGit.Name())
}

// recordMaterializedGit records the Git of a copied worker's folder, one view per root. A later process
// that re-derives the worker's changes needs what each repository started from, to tell which refs the
// worker moved.
func recordMaterializedGit(services *layeredServices, view *adapter.PreparedView, workerID, branchRoot string) error {
	record := materializedGitRecord{Format: materializedGitFormat}
	for _, bound := range adapter.CopiedGitBindings(view, workerID, branchRoot) {
		worktreeRel, err := filepath.Rel(branchRoot, bound.WorktreeDir)
		if err != nil {
			return err
		}
		repos, err := services.privateGit.MaterializedReposOf(bound.ViewID)
		if err != nil {
			return err
		}
		record.Views = append(record.Views, materializedGitView{
			ViewID: bound.ViewID, WorkerID: bound.WorkerID, CoreViewID: bound.CoreViewID, RootID: bound.RootID,
			TrunkDir: bound.TrunkDir, WorktreeDir: bound.WorktreeDir, WorktreeRel: worktreeRel, BranchDir: bound.BranchDir,
			Repos: repos,
		})
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.PathLocation(materializedGitRecordPath(branchRoot)),
		Source:   strings.NewReader(string(raw)), Mode: 0o600, DirMode: 0o700,
	})
	return err
}

// offerMaterializedBranchesForRecovery makes each materialized branch an earlier process left ready to
// be reopened. Nothing is read until a worker's completion or a capture asks, because that re-derives
// the worker's changes with the same stat-and-hash capture any other capture uses.
func (m *Manager) offerMaterializedBranchesForRecovery(ctx context.Context) error {
	trees, err := ListJobTrees(ctx, m.placement.branchRoot)
	if err != nil {
		return err
	}
	for _, tree := range trees {
		if tree.Presence != TreePresent {
			continue
		}
		present, err := adapter.HasStatManifest(enginepaths.StatManifestForBranchRoot(tree.Root))
		if err != nil {
			slog.WarnContext(ctx, "materialized branch manifest unreadable", "job_id", tree.JobID, "err", err)
			continue
		}
		if !present {
			continue
		}
		clean := filepath.Clean(tree.Root)
		meta, err := ReadBranchMeta(m.placement.stateRoot, clean)
		if err != nil {
			slog.WarnContext(ctx, "materialized branch metadata unreadable", "job_id", tree.JobID, "err", err)
			continue
		}
		if meta.folderState() != folderMaterialized || m.connections.index.held(clean) != nil || BranchHeld(clean) {
			continue
		}
		m.offerMaterializedBranch(clean, tree.JobID, meta)
		if err := m.republishLostCheckpoint(ctx, clean); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// The branch stays offered with its files and metadata, so using this worker's work reports the damage.
			slog.WarnContext(ctx, "republish materialized checkpoint", "job_id", tree.JobID, "err", err)
		}
	}
	return nil
}

// Recovery and cancellation both release the live view before settlement can inspect the copy.
func (m *Manager) offerMaterializedBranch(root, jobID string, meta JobMeta) {
	branchClaimsMu.Lock()
	defer branchClaimsMu.Unlock()
	if _, known := branchClaimStates[root]; !known {
		branchClaimStates[root] = branchClaimRecord{
			state: snapshotFromJobMeta(root, meta),
			reopen: func(ctx context.Context) (*branchLayeredView, error) {
				view, err := m.reopenMaterializedBranch(ctx, root, jobID)
				return view, branchUnreadable(ctx, m.placement.stateRoot, root, err)
			},
		}
	}
}

// republishLostCheckpoint serves a branch whose metadata names a checkpoint no store holds: if the
// checkpoint exists in a restored or relocated store, it keeps that checkpoint. Otherwise the tree is
// published again: under the same id, which the round's result is asked for by, if the tree still holds
// what that checkpoint held, and under a new one if not.
func (m *Manager) republishLostCheckpoint(ctx context.Context, branchRoot string) error {
	dir, err := openBranchMeta(m.placement.stateRoot, branchRoot)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	meta, err := loadHeldMeta(dir)
	if err != nil || meta.LastPublishedCheckpointID == "" {
		return err
	}
	storeDir := filepath.Join(enginepaths.WorkerRecoveryRootUnder(m.placement.stateRoot), "checkpoints")
	if coord := m.recoveryCoordinator(); coord != nil && coord.CheckpointStore() != nil {
		storeDir = coord.CheckpointStore().RootDir()
	}
	store, _, err := locatePublication(meta, []string{storeDir}, meta.LastPublishedCheckpointID)
	if err != nil && !errors.Is(err, checkpoint.ErrCheckpointNotFound) {
		return fmt.Errorf("%w: %w", recovery.ErrIncompleteCheckpoint, err)
	}
	if err == nil {
		storeDir := store.RootDir()
		if storeDir == meta.CheckpointStoreDir {
			return nil
		}
		meta.CheckpointStoreDir = storeDir
		return writeHeldMeta(dir, meta, replaceRecord)
	}
	if meta.LastPublishedCheckpointDigest != "" {
		if err := restoreCheckpoint(ctx, m.placement.stateRoot, branchRoot, meta); !errors.Is(err, checkpoint.ErrContentChanged) {
			return err
		}
	}
	_, err = PublishBranchCheckpoint(ctx, m.placement.stateRoot, branchRoot)
	return err
}

// restoreCheckpoint publishes a lost checkpoint again under its own id, or fails with ErrContentChanged.
func restoreCheckpoint(ctx context.Context, stateRoot, branchRoot string, meta JobMeta) error {
	view, handled, leave, err := branchCaptureView(ctx, stateRoot, branchRoot)
	if err != nil || !handled {
		return err
	}
	defer leave()
	_, err = publishLayeredCheckpoint(ctx, branchRoot, view, meta.LastPublishedCheckpointID, meta.LastPublishedCheckpointDigest, nil)
	return err
}

func (m *Manager) reopenMaterializedBranch(ctx context.Context, branchRoot, jobID string) (*branchLayeredView, error) {
	services, err := m.layered() //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
	if err != nil {
		return nil, err
	}
	dir, err := openBranchMeta(m.placement.stateRoot, branchRoot)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	metaDir := filepath.Clean(dir.Name())
	meta, err := loadHeldMeta(dir)
	if err != nil {
		return nil, err
	}
	viewID := strings.TrimSpace(meta.ViewID)
	if viewID == "" {
		viewID = jobID
	}
	eager := adapter.NewEagerCopyAdapter()
	// The tree holds the result; the old backing only held what the last capture derived from it.
	backing := filepath.Join(metaDir, enginepaths.WorkerBacking.Name())
	if err := dir.RemoveAll(enginepaths.WorkerBacking.Name()); err != nil {
		return nil, err
	}
	layout, err := layoutFromJobMeta(meta)
	if err != nil {
		return nil, err
	}
	targets, err := branchTargetDirs(branchRoot, grantsForSources(layout.Roots))
	if err != nil {
		return nil, err
	}
	parents, err := meta.checkedParents(ctx, branchRoot, services.recovery)
	if err != nil {
		return nil, err
	}
	view, err := eager.Reopen(ctx, adapter.ReopenRequest{
		ViewID: viewID, RuntimeDir: workerRuntimeDir(m.placement.branchRoot, branchRoot),
		BackingDir: backing, StatManifestPath: enginepaths.StatManifestForBranchRoot(branchRoot),
		WorkspaceDirs: targets, PristineDir: enginepaths.PristineTreeForBranchRoot(branchRoot), ParentLayers: parents.Layers,
	})
	if err != nil {
		return nil, err
	}
	projectID := filepath.Base(filepath.Dir(branchRoot))
	if journal, err := services.recovery.LoadWorkerJournal(jobID); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	} else if err == nil && journal.ProjectID != "" {
		projectID = journal.ProjectID
	}
	cv, err := services.coordinator.AdoptPreparedView(ctx, claim.ClaimRequest{
		Identity:     claim.ClaimIdentity{WorkerID: jobID, ProjectID: projectID, ViewID: viewID, SourceGeneration: 1},
		Hooks:        claim.ClaimHooks{Retention: services.retention, PrivateGit: services.privateGit},
		ParentLayers: parents.Layers, ParentCheckpointIDs: parents.CheckpointIDs,
	}, eager, view)
	if err != nil {
		return nil, err
	}
	if err := readoptMaterializedRepos(ctx, services, branchRoot, view.Core); err != nil {
		return nil, errors.Join(err, rollBackClaim(ctx, services, jobID, viewID))
	}
	layered, err := bindMaterializedPublisher(cv, projectID, services)
	if err != nil {
		return nil, errors.Join(err, rollBackClaim(ctx, services, jobID, viewID))
	}
	m.recordBranchViews(branchRoot, WorkspaceStrategySelection{
		AdapterID: eager.ID(), Strategy: ProvisionMaterializedEagerCopy, Facts: eager.Facts(), Adapter: eager,
		Selection: adapter.SelectionFacts{Provider: eager.ID(), Reason: meta.SelectionReason, DeclaredCost: meta.DeclaredCost},
	}, view)
	recordBranchClaimState(branchRoot, cv, cv.State, layered)
	parkIdleView(view)
	return layered, nil
}

// parkIdleView lets the volume holding a materialized branch go while no core operation runs on it.
// A worker writes that branch directly, so its core is touched only to capture and promote.
func parkIdleView(view *adapter.PreparedView) {
	if view != nil && view.Core != nil && view.Facts.PreparationKind == adapter.PreparationMaterialized {
		view.Core.ParkBacking()
	}
}

// adoptRecoveredMaterializedView gives a view recovery rebuilt on the materialized adapter what a
// claim gives a new one.
func (m *Manager) adoptRecoveredMaterializedView(ctx context.Context, branchRoot, jobID, projectID string, parents []string, adp adapter.Adapter, view *adapter.PreparedView) error {
	services, err := m.layered() //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
	if err != nil {
		return err
	}
	cv, err := services.coordinator.AdoptPreparedView(ctx, claim.ClaimRequest{
		Identity:            claim.ClaimIdentity{WorkerID: jobID, ProjectID: projectID, ViewID: view.ViewID, SourceGeneration: 1},
		Hooks:               claim.ClaimHooks{Retention: services.retention, PrivateGit: services.privateGit},
		ParentCheckpointIDs: parents,
	}, adp, view)
	if err != nil {
		return err
	}
	if err := recordMaterializedGit(services, view, jobID, branchRoot); err != nil {
		return errors.Join(err, rollBackClaim(ctx, services, jobID, view.ViewID))
	}
	layered, err := bindMaterializedPublisher(cv, projectID, services)
	if err != nil {
		return errors.Join(err, rollBackClaim(ctx, services, jobID, view.ViewID))
	}
	recordBranchClaimState(branchRoot, cv, cv.State, layered)
	return nil
}

// materializedViewOf finds a branch's materialized view: the live one, one an earlier process left
// that recovery offered, or, for a read alone, one reopened just to list changes. The read holds the
// folder until it is closed.
func materializedViewOf(ctx context.Context, stateRoot, branchRoot string, storage *recovery.WorkingProof) (*branchRead, bool, error) {
	rec, leave, err := enterFolder(ctx, branchRoot, sharedUse)
	if err != nil {
		return nil, true, err
	}
	return materializedViewIn(ctx, stateRoot, branchRoot, storage, rec, leave)
}

// materializedViewIn is materializedViewOf in a folder that the caller holds and passes on.
func materializedViewIn(ctx context.Context, stateRoot, branchRoot string, storage *recovery.WorkingProof, rec branchClaimRecord, leave func()) (read *branchRead, found bool, err error) {
	defer func() {
		if read == nil {
			leave()
		}
	}()
	clean := filepath.Clean(branchRoot)
	if rec.claimed != nil && rec.claimed.Prepared != nil {
		if rec.claimed.Prepared.Facts.PreparationKind != adapter.PreparationMaterialized {
			return nil, false, nil
		}
		return &branchRead{PreparedView: rec.claimed.Prepared, leave: leave}, true, nil
	}
	manifest := enginepaths.StatManifestForBranchRoot(clean)
	if _, err := os.Lstat(manifest); errors.Is(err, os.ErrNotExist) {
		meta, readErr := ReadBranchMeta(stateRoot, clean)
		if readErr != nil {
			return nil, true, branchUnreadable(ctx, stateRoot, clean, readErr)
		}
		if meta.RequiresCopyBase() {
			return nil, true, branchUnreadable(ctx, stateRoot, clean, err)
		}
		return nil, false, nil
	} else if err != nil {
		return nil, true, err
	}
	view, err := reopenForRead(ctx, stateRoot, clean, manifest, storage)
	if err != nil {
		return nil, true, branchUnreadable(ctx, stateRoot, clean, err)
	}
	return &branchRead{PreparedView: view, temporary: true, leave: leave}, true, nil
}

func reopenForRead(ctx context.Context, stateRoot, branchRoot, manifest string, storage *recovery.WorkingProof) (*adapter.PreparedView, error) {
	meta, err := ReadBranchMeta(stateRoot, branchRoot)
	if err != nil {
		return nil, err
	}
	layout, err := layoutFromJobMeta(meta)
	if err != nil {
		return nil, err
	}
	targets, err := branchTargetDirs(branchRoot, grantsForSources(layout.Roots))
	if err != nil {
		return nil, err
	}
	parents, err := meta.surveyParents(ctx, stateRoot, branchRoot, storage)
	if err != nil {
		return nil, err
	}
	// A restore can move both the copy and its base. Neither the old
	// manifest paths nor another worker's open view identify this read.
	cache := filepath.Join(enginepaths.MetaDirForBranchRoot(branchRoot), enginepaths.WorkerReadCache.Name())
	return adapter.NewEagerCopyAdapter().Reopen(ctx, adapter.ReopenRequest{
		ViewID: uuid.NewString(), RuntimeDir: cache, WorkspaceDirs: targets,
		PristineDir: enginepaths.PristineTreeForBranchRoot(branchRoot), StatManifestPath: manifest, ParentLayers: parents.Layers,
	})
}

func heldMaterializedView(ctx context.Context, stateRoot string, held HeldFolder, storage *recovery.WorkingProof) (*branchRead, bool, error) {
	if held.root == "" {
		return nil, true, ErrBranchRetained
	}
	return materializedViewIn(ctx, stateRoot, held.root, storage, recordedFolder(held.root), func() {})
}

func materializedChanges(ctx context.Context, stateRoot, branchRoot string, use BranchUse, storage *recovery.WorkingProof) (_ []layeredfs.PathChange, _ bool, err error) {
	view, ok, err := materializedViewOf(ctx, stateRoot, branchRoot, storage)
	if !ok || err != nil {
		return nil, ok, err
	}
	defer view.close(ctx, &err)
	return readMaterializedChanges(ctx, branchRoot, view, use)
}

func materializedChangesIn(ctx context.Context, stateRoot string, held HeldFolder, use BranchUse, storage *recovery.WorkingProof) (_ []layeredfs.PathChange, _ bool, err error) {
	view, ok, err := heldMaterializedView(ctx, stateRoot, held, storage)
	if !ok || err != nil {
		return nil, ok, err
	}
	defer view.close(ctx, &err)
	return readMaterializedChanges(ctx, held.root, view, use)
}

func readMaterializedChanges(ctx context.Context, branchRoot string, view *branchRead, use BranchUse) ([]layeredfs.PathChange, bool, error) {
	// After settlement the adapter no longer owns Git. Disposal verifies
	// the repositories on disk in the same walk as the other files.
	if use != ReleaseEmptyBranch {
		branchClaimsMu.RLock()
		layered := branchClaimStates[filepath.Clean(branchRoot)].layered
		branchClaimsMu.RUnlock()
		if err := checkMaterializedRepositories(branchRoot, layered); err != nil {
			return nil, true, err
		}
	}
	changed, _, err := adapter.NewEagerCopyAdapter().ChangedEntries(ctx, view.ViewID)
	if err != nil {
		return nil, true, err
	}
	return changed, true, nil
}

// holdsOnlySpecials reports a folder that no changed path below it implies. Sockets and pipes do not:
// nothing of them is kept.
func holdsOnlySpecials(folder string) (bool, error) {
	children, err := os.ReadDir(folder)
	if err != nil && !errors.Is(err, os.ErrPermission) {
		return false, err
	}
	return !slices.ContainsFunc(children, func(child os.DirEntry) bool {
		return !layeredfs.KindFromMode(child.Type()).IsSpecial()
	}), nil
}

func materializedSpecials(ctx context.Context, stateRoot, branchRoot string) (_ []layeredfs.QualifiedPath, err error) {
	view, ok, err := materializedViewOf(ctx, stateRoot, branchRoot, nil)
	if !ok || err != nil {
		return nil, err
	}
	defer view.close(ctx, &err)
	_, stats, err := adapter.NewEagerCopyAdapter().ChangedPaths(ctx, view.ViewID)
	return stats.Specials, err
}

func materializedChangedWorkingFiles(ctx context.Context, stateRoot, branchRoot string) (_ []recovery.ChangedWorkingFile, err error) {
	view, ok, err := materializedViewOf(ctx, stateRoot, branchRoot, nil)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("branch %s has no materialized view", branchRoot)
	}
	defer view.close(ctx, &err)
	return readMaterializedChangedWorkingFiles(ctx, view)
}

func materializedChangedWorkingFilesIn(ctx context.Context, stateRoot string, held HeldFolder) (_ []recovery.ChangedWorkingFile, err error) {
	view, ok, err := heldMaterializedView(ctx, stateRoot, held, nil)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("branch %s has no materialized view", held.root)
	}
	defer view.close(ctx, &err)
	return readMaterializedChangedWorkingFiles(ctx, view)
}

func readMaterializedChangedWorkingFiles(ctx context.Context, view *branchRead) ([]recovery.ChangedWorkingFile, error) {
	reader := adapter.NewEagerCopyAdapter()
	changed, stats, err := reader.ChangedPaths(ctx, view.ViewID)
	if err != nil {
		return nil, err
	}
	workspaces := make(map[string]string, len(view.Roots))
	for _, r := range view.Roots {
		workspaces[r.RootID] = r.WorkspacePath
	}
	out := make([]recovery.ChangedWorkingFile, 0, len(changed))
	for _, qp := range changed {
		abs := filepath.Join(workspaces[qp.RootID], filepath.FromSlash(qp.Rel))
		info, err := workspacebaseline.BranchEntryInfo(workspaces[qp.RootID], abs)
		if err != nil {
			return nil, err
		}
		if info != nil && info.IsDir() {
			if bare, err := holdsOnlySpecials(abs); err != nil {
				return nil, err
			} else if !bare {
				continue
			}
		}
		if info == nil && reader.IsDirectoryBase(view.ViewID, qp) {
			continue
		}
		file := recovery.ChangedWorkingFile{Path: qp}
		if info != nil {
			file.Source = abs
		}
		out = append(out, file)
	}
	for _, qp := range stats.Specials {
		// One that replaced a file is in the changed paths already, as a deletion.
		if !slices.Contains(changed, qp) {
			out = append(out, recovery.ChangedWorkingFile{Path: qp, Source: filepath.Join(workspaces[qp.RootID], filepath.FromSlash(qp.Rel))})
		}
	}
	return out, nil
}
