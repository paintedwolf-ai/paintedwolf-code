package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/filelock"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/viewconfine"
	"github.com/lycaon/lycaon/internal/layeredfs/claim"
	"github.com/lycaon/lycaon/internal/layeredfs/consumer"
	"github.com/lycaon/lycaon/internal/layeredfs/observation"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workcount"
)

// BranchViewBoundary reads what a process of this branch must not reach, as of each launch: its own
// view's boundary and every live view's listener, since another view's may start after this worker did.
func BranchViewBoundary(branchRoot string) func() confine.ViewBoundary {
	clean := filepath.Clean(branchRoot)
	return func() confine.ViewBoundary {
		var ports []uint16
		var boundary confine.ViewBoundary
		for _, m := range liveManagers() {
			viewPorts, own, held := m.viewBoundary(clean)
			ports = append(ports, viewPorts...)
			if held {
				boundary = own
			}
		}
		boundary.DeniedLoopbackPorts = ports
		return boundary
	}
}

// viewBoundary lists the listeners of this manager's live views, and the boundary of branchRoot's own
// view when it has one.
func (m *Manager) viewBoundary(branchRoot string) (ports []uint16, own confine.ViewBoundary, held bool) {
	m.claimsMu.RLock()
	defer m.claimsMu.RUnlock()
	for root, rec := range m.claims {
		if rec.claimed == nil || rec.claimed.Prepared == nil {
			continue
		}
		view := viewconfine.Boundary(rec.claimed.Prepared)
		ports = append(ports, view.DeniedLoopbackPorts...)
		if root == branchRoot {
			own, held = view, true
			if len(view.ReopenedPaths) > 0 {
				// A multi-root branch holds its mounts below this directory.
				own.ReopenedPaths = append(own.ReopenedPaths, branchRoot)
			}
		}
	}
	return ports, own, held
}

// BranchWorkspaceState returns the typed WorkspaceStateSnapshot and DispatchWorkspaceReceipt for a branch.
func BranchWorkspaceState(branchRoot string) (claim.WorkspaceStateSnapshot, claim.DispatchWorkspaceReceipt, bool) {
	clean := filepath.Clean(branchRoot)
	rec, ok := liveClaim(clean)
	if ok {
		return rec.state, claim.BuildReceipt(rec.state), true
	}
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(clean))
	if err != nil {
		return claim.WorkspaceStateSnapshot{}, claim.DispatchWorkspaceReceipt{}, false
	}
	snap := snapshotFromJobMeta(clean, meta)
	return snap, claim.BuildReceipt(snap), true
}

const provisionLockSuffix = ".provision.lock"

func tryWorkspaceProvisionLock(branchRoot string) (func(), error) {
	file, err := filelock.Open(branchRoot + provisionLockSuffix)
	if err != nil {
		return nil, err
	}
	held, err := filelock.TryExclusive(file)
	if err != nil || !held {
		_ = file.Close()
		if err != nil {
			return nil, err
		}
		return nil, ErrBranchInUse
	}
	return func() {
		_ = filelock.Unlock(file)
		_ = file.Close()
	}, nil
}

func acquireWorkspaceProvisionLock(ctx context.Context, branchRoot string) (func(), error) {
	file, err := filelock.Open(branchRoot + provisionLockSuffix)
	if err != nil {
		return nil, err
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	tick := workcount.StartPoll(ctx, "workspace.acquireWorkspaceProvisionLock", 10*time.Millisecond)
	defer tick.Stop()
	for {
		held, lockErr := filelock.TryExclusive(file)
		if lockErr != nil {
			_ = file.Close()
			return nil, lockErr
		}
		if held {
			return func() {
				_ = filelock.Unlock(file)
				_ = file.Close()
			}, nil
		}
		select {
		case <-ctx.Done():
			_ = file.Close()
			return nil, ctx.Err()
		case <-ticker.C:
			tick.Wake()
		}
	}
}

func prepareMountedWorkspaceView(ctx context.Context, m *Manager, binding *Binding, sources []projectroot.RootRef, choice WorkspaceStrategySelection, parents recovery.StackedParents) (*adapter.PreparedView, *claim.ClaimedView, error) {
	services, err := m.layered() //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
	if err != nil {
		return nil, nil, err
	}
	grants := grantsForSources(sources)
	targetDirs, err := branchTargetDirs(binding.Root, grants)
	if err != nil {
		return nil, nil, err
	}
	primaryPath := primarySourcePath(sources)
	tracker, err := observation.NewTracker(observation.TrackerConfig{ViewID: binding.ID, Facts: observation.UnknownVisibilityFacts(string(choice.AdapterID))})
	if err != nil {
		return nil, nil, err
	}
	_, hints, _ := workspaceSelectionFromContext(ctx)
	projKey := enginepaths.ProjectKey(primaryPath)
	projectID := workspaceProjectFromContext(ctx, projKey)
	metaDir := enginepaths.MetaDirForBranchRoot(binding.Root)
	cv, snap, err := services.coordinator.ClaimSelectedView(ctx, claim.ClaimRequest{
		HiddenPaths: m.hiddenEnginePaths(),
		HiddenNames: m.hiddenEngineNames(),
		Identity: claim.ClaimIdentity{
			WorkerID:         binding.ID,
			ProjectID:        projectID,
			ViewID:           binding.ID,
			SourceGeneration: 1,
		},
		Storage: claim.ClaimStorage{
			RuntimeDir:     filepath.Join(m.branchRoot, adapterRuntimeDirName, projKey),
			BackingDir:     filepath.Join(metaDir, "backing"),
			MetadataPath:   filepath.Join(metaDir, "view-metadata.json"),
			TargetRootDirs: targetDirs,
		},
		Grants:              grants,
		FocusPathHints:      hints,
		SelectionFacts:      choice.Selection,
		ParentLayers:        parents.Layers,
		ParentCheckpointIDs: parents.CheckpointIDs,
		Hooks: claim.ClaimHooks{
			Retention:         services.retention,
			VerifyConfinement: m.selector.VerifyViewConfinement,
			PrivateGit:        services.privateGit,
			Quiesce:           viewWritersHeldByBarrier,
			FlushClient:       viewWritersHeldByBarrier,
			Observations:      tracker,
		},
	}, choice.Adapter, choice.Probe)
	if err != nil {
		m.recordClaim(binding.Root, branchClaimRecord{state: snap})
		return nil, nil, err
	}
	if len(sources) > 1 {
		if err := services.privateGit.BindViewBranch(binding.ID, binding.Root); err != nil {
			return nil, nil, errors.Join(err, rollBackClaim(ctx, services, binding.ID, binding.ID))
		}
	}
	layered, err := bindViewConsumer(binding.Root, cv, projectID, tracker, services)
	if err != nil {
		return nil, nil, errors.Join(err, rollBackClaim(ctx, services, binding.ID, binding.ID))
	}
	m.recordClaim(binding.Root, branchClaimRecord{claimed: cv, state: snap, layered: layered})
	return cv.Prepared, cv, nil
}

// rollBackClaim releases a view its claim could not finish. A failure stays in the coordinator's
// custody and the recovery records stay, so a retry or startup settles the same facts.
func rollBackClaim(ctx context.Context, services *layeredServices, workerID, viewID string) error {
	if err := services.coordinator.ReleaseWorkerView(ctx, viewID, services.retention); err != nil {
		return err
	}
	return services.recovery.ForgetReleasedView(workerID, viewID)
}

// adoptRecoveredMountedView gives a view recovery rebuilt the records a claim gives a new one: an
// Engine for its consumers, a publisher for completion, and settlement through the coordinator.
func (m *Manager) adoptRecoveredMountedView(ctx context.Context, branchRoot, jobID, projectID string, adp adapter.Adapter, view *adapter.PreparedView) error {
	services, err := m.layered() //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
	if err != nil {
		return err
	}
	tracker, err := observation.NewTracker(observation.TrackerConfig{ViewID: view.ViewID, Facts: observation.UnknownVisibilityFacts(string(adp.ID()))})
	if err != nil {
		return err
	}
	cv, err := services.coordinator.AdoptPreparedView(ctx, claim.ClaimRequest{
		Identity:            claim.ClaimIdentity{WorkerID: jobID, ProjectID: projectID, ViewID: view.ViewID, SourceGeneration: 1},
		Hooks:               claim.ClaimHooks{Retention: services.retention, PrivateGit: services.privateGit},
		ParentCheckpointIDs: recoveredParentCheckpointIDs(services, branchRoot, jobID),
	}, adp, view)
	if err != nil {
		return err
	}
	layered, err := bindViewConsumer(branchRoot, cv, projectID, tracker, services)
	if err != nil {
		return errors.Join(err, rollBackClaim(ctx, services, jobID, view.ViewID))
	}
	m.recordClaim(branchRoot, branchClaimRecord{claimed: cv, state: cv.State, layered: layered})
	return nil
}

// viewWritersHeldByBarrier is the barrier's writer step for an engine-served view. The server holds
// every mutation at the gate for the barrier's whole span, including from a worker's background
// process, so there is nothing further to stop and no writable mapping the engine holds.
func viewWritersHeldByBarrier(context.Context, string) error { return nil }

// refuseLiveBranchView stops a rebuild from recursing through a mount or discarding an unsettled
// view. A record whose view something else settled, such as recovery, no longer holds the branch.
func (m *Manager) refuseLiveBranchView(branchRoot, jobID string) error {
	if err := RefuseMountedBranch(branchRoot); err != nil {
		return err
	}
	services, err := m.layered()
	if err != nil {
		return err
	}
	if services.coordinator.SettlementUnresolved(jobID) {
		return fmt.Errorf("%w: view %q", claim.ErrSettlementUnresolved, jobID)
	}
	rec, _ := m.claimOf(branchRoot)
	if rec.layered == nil {
		return nil
	}
	if rec.layered.engine == nil {
		if err := settleMaterializedBranchView(context.Background(), rec.layered); err != nil {
			return err
		}
		m.forgetBranchViews(branchRoot)
		m.forgetClaim(branchRoot)
		return nil
	}
	if supervisor, ok := rec.claimed.Adapter.(adapter.MountSupervisor); ok && rec.layered.services == services && supervisor.IsViewActive(rec.layered.viewID) {
		return ErrBranchInUse
	}
	m.forgetSettledBranchClaim(branchRoot)
	return nil
}

// forgetSettledBranchClaim drops the live records of a view another path settled through its adapter.
func (m *Manager) forgetSettledBranchClaim(branchRoot string) {
	rec, _ := m.claimOf(branchRoot)
	if rec.layered != nil {
		if rec.layered.engine != nil {
			consumer.UnregisterEngine(rec.layered.engine)
		}
		rec.layered.services.coordinator.ForgetSettledView(rec.layered.viewID)
	}
	m.forgetClaim(branchRoot)
}

func (m *Manager) createBranchSkeleton(
	ctx context.Context,
	branchRoot string,
	layout SandboxLayout,
	jobID string,
) (*Binding, error) {
	if err := m.refuseLiveBranchView(branchRoot, jobID); err != nil { //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(branchRoot), 0o700); err != nil {
		return nil, classifyProvisionError(err)
	}
	metaDir := enginepaths.MetaDirForBranchRoot(branchRoot)
	_ = os.RemoveAll(metaDir)
	if err := os.RemoveAll(branchRoot); err != nil {
		return nil, classifyProvisionError(err)
	}
	if err := os.MkdirAll(branchRoot, 0o750); err != nil {
		return nil, classifyProvisionError(err)
	}
	if len(layout.Roots) > 1 {
		for _, root := range layout.Roots {
			dir, err := projectroot.BranchDirForID(root.ID)
			if err != nil {
				_ = os.RemoveAll(branchRoot)
				return nil, err
			}
			if err := os.MkdirAll(filepath.Join(branchRoot, dir), 0o750); err != nil {
				_ = os.RemoveAll(branchRoot)
				return nil, classifyProvisionError(err)
			}
		}
	}
	if err := WriteJobMeta(metaDir, jobMetaFromLayout(layout)); err != nil {
		_ = os.RemoveAll(branchRoot)
		_ = os.RemoveAll(metaDir)
		return nil, err
	}
	reportPreparation(ctx, PreparationProgress{Stage: "branch_created"})
	return &Binding{ID: jobID, Root: branchRoot}, nil
}

func validateBranchDirectories(branchRoot string, layout SandboxLayout) error {
	if len(layout.Roots) == 1 {
		return nil
	}
	for _, root := range layout.Roots {
		dir, err := projectroot.BranchDirForID(root.ID)
		if err != nil {
			return err
		}
		path := filepath.Join(branchRoot, dir)
		info, err := os.Lstat(path)
		if err != nil {
			return fmt.Errorf("worker branch root %q is unavailable: %w", root.ID, err)
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("worker branch root %q is not a directory", root.ID)
		}
	}
	return nil
}
