package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/filelock"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/viewconfine"
	"github.com/lycaon/lycaon/internal/layeredfs/claim"
	"github.com/lycaon/lycaon/internal/layeredfs/consumer"
	"github.com/lycaon/lycaon/internal/layeredfs/observation"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workcount"
	"github.com/lycaon/lycaon/internal/workerplacement"
)

type branchClaimRecord struct {
	claimed *claim.ClaimedView
	state   claim.WorkspaceStateSnapshot
	layered *branchLayeredView
	// reopen rebuilds the view of a materialized branch an earlier process left.
	reopen func(context.Context) (*branchLayeredView, error)
}

var (
	branchClaimsMu    sync.RWMutex
	branchClaimStates = make(map[string]branchClaimRecord)
)

func recordBranchClaimState(branchRoot string, cv *claim.ClaimedView, snap claim.WorkspaceStateSnapshot, layered *branchLayeredView) {
	branchClaimsMu.Lock()
	branchClaimStates[filepath.Clean(branchRoot)] = branchClaimRecord{claimed: cv, state: snap, layered: layered}
	branchClaimsMu.Unlock()
}

func releaseBranchClaimState(branchRoot string) {
	branchClaimsMu.Lock()
	delete(branchClaimStates, filepath.Clean(branchRoot))
	branchClaimsMu.Unlock()
}

// BranchViewBoundary reads what a process of this branch must not reach, as of each launch: its own
// view's boundary and every live view's listener, since another view's may start after this worker did.
func BranchViewBoundary(branchRoot string) func() confine.ViewBoundary {
	clean := filepath.Clean(branchRoot)
	return func() confine.ViewBoundary {
		branchClaimsMu.RLock()
		defer branchClaimsMu.RUnlock()
		var ports []uint16
		var boundary confine.ViewBoundary
		for root, rec := range branchClaimStates {
			if rec.claimed == nil || rec.claimed.Prepared == nil {
				continue
			}
			view := viewconfine.Boundary(rec.claimed.Prepared)
			ports = append(ports, view.DeniedLoopbackPorts...)
			if root == clean {
				boundary = view
				if len(view.ReopenedPaths) > 0 {
					// A multi-root branch holds its mounts below this directory.
					boundary.ReopenedPaths = append(boundary.ReopenedPaths, clean)
				}
			}
		}
		boundary.DeniedLoopbackPorts = ports
		return boundary
	}
}

// BranchWorkspaceState returns the typed WorkspaceStateSnapshot of a branch.
func BranchWorkspaceState(branchRoot string) (claim.WorkspaceStateSnapshot, bool) {
	clean := filepath.Clean(branchRoot)
	branchClaimsMu.RLock()
	rec, ok := branchClaimStates[clean]
	branchClaimsMu.RUnlock()
	if ok {
		return rec.state, true
	}
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(clean))
	if err != nil {
		return claim.WorkspaceStateSnapshot{}, false
	}
	return snapshotFromJobMeta(clean, meta), true
}

const provisionLockSuffix = ".provision.lock"

func tryWorkspaceProvisionLock(project *os.Root, jobID string) (func(), error) {
	file, err := openBranchLock(project, jobID+provisionLockSuffix)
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
	if err := checkHeldLock(project, file); err != nil {
		_ = file.Close()
		return nil, err
	}
	return func() {
		_ = filelock.Unlock(file)
		_ = file.Close()
	}, nil
}

type provisionLock struct {
	project *os.Root
	unlock  func()
	file    *os.File
	created bool
}

func (lock *provisionLock) close() {
	lock.unlock()
	_ = lock.project.Close()
}

func (lock *provisionLock) removeCreated() error {
	if !lock.created {
		return nil
	}
	if err := checkHeldLock(lock.project, lock.file); err != nil {
		return err
	}
	return removeBranchLock(lock.project, filepath.Base(lock.file.Name()))
}

func acquireWorkspaceProvisionLock(ctx context.Context, stateRoot, branchRoot string) (*provisionLock, error) {
	project, err := openBranchProject(stateRoot, branchRoot, true)
	if err != nil {
		return nil, err
	}
	if err := checkProject(project); err != nil {
		_ = project.Close()
		return nil, err
	}
	lock := &provisionLock{project: project}
	name := filepath.Base(branchRoot) + provisionLockSuffix
	file, err := project.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		file, err = openBranchLock(project, name)
	} else if err == nil {
		lock.created = true
	}
	if err != nil {
		_ = project.Close()
		return nil, err
	}
	lock.file = file
	lock.unlock, err = waitForProvisionLock(ctx, project, file)
	if err != nil {
		_ = project.Close()
		return nil, err
	}
	return lock, nil
}

func waitForProvisionLock(ctx context.Context, project *os.Root, file *os.File) (func(), error) {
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
			if err := checkHeldLock(project, file); err != nil {
				_ = file.Close()
				return nil, err
			}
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
			RuntimeDir:     workerRuntimeDir(m.branchRoot, binding.Root),
			BackingDir:     filepath.Join(metaDir, enginepaths.WorkerBacking.Name()),
			MetadataPath:   filepath.Join(metaDir, enginepaths.WorkerView.Name()),
			BranchDir:      binding.Root,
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
		recordBranchClaimState(binding.Root, nil, snap, nil)
		return nil, nil, err
	}
	layered, err := bindViewConsumer(binding.Root, cv, projectID, tracker, services)
	if err != nil {
		return nil, nil, errors.Join(err, rollBackClaim(ctx, services, binding.ID, binding.ID))
	}
	recordBranchClaimState(binding.Root, cv, snap, layered)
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
func (m *Manager) adoptRecoveredMountedView(ctx context.Context, branchRoot, jobID, projectID string, parents []string, adp adapter.Adapter, view *adapter.PreparedView) error {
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
		ParentCheckpointIDs: parents,
	}, adp, view)
	if err != nil {
		return err
	}
	layered, err := bindViewConsumer(branchRoot, cv, projectID, tracker, services)
	if err != nil {
		return errors.Join(err, rollBackClaim(ctx, services, jobID, view.ViewID))
	}
	recordBranchClaimState(branchRoot, cv, cv.State, layered)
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
	branchClaimsMu.RLock()
	rec := branchClaimStates[filepath.Clean(branchRoot)]
	branchClaimsMu.RUnlock()
	if rec.layered == nil {
		return nil
	}
	if rec.layered.engine == nil {
		if err := settleMaterializedBranchView(context.Background(), rec.layered); err != nil {
			return err
		}
		m.forgetBranchViews(branchRoot)
		releaseBranchClaimState(branchRoot)
		return nil
	}
	if supervisor, ok := rec.claimed.Adapter.(adapter.MountSupervisor); ok && rec.layered.services == services && supervisor.IsViewActive(rec.layered.viewID) {
		return ErrBranchInUse
	}
	forgetSettledBranchClaim(branchRoot)
	return nil
}

// forgetSettledBranchClaim drops the live records of a view another path settled through its adapter.
func forgetSettledBranchClaim(branchRoot string) {
	branchClaimsMu.RLock()
	rec := branchClaimStates[filepath.Clean(branchRoot)]
	branchClaimsMu.RUnlock()
	if rec.layered != nil {
		if rec.layered.engine != nil {
			consumer.UnregisterEngine(rec.layered.engine)
		}
		rec.layered.services.coordinator.ForgetSettledView(rec.layered.viewID)
	}
	releaseBranchClaimState(branchRoot)
}

type skeletonPurpose uint8

const (
	newWorker skeletonPurpose = iota
	rebuildWorker
)

func (m *Manager) createBranchSkeleton(
	ctx context.Context,
	project *os.Root,
	branchRoot string,
	meta JobMeta,
	purpose skeletonPurpose,
) (*Binding, error) {
	jobID := BranchName(branchRoot)
	layout, err := layoutFromJobMeta(meta)
	if err != nil {
		return nil, err
	}
	if err := m.CheckFolder(ctx, branchRoot); err != nil {
		return nil, err
	}
	if err := m.refuseLiveBranchView(branchRoot, jobID); err != nil { //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
		return nil, err
	}
	if err := checkProject(project); err != nil {
		return nil, err
	}
	if purpose == rebuildWorker {
		if err := removeReleasedTree(ctx, m.stateRoot, project, branchRoot, m, nil); err != nil {
			return nil, err
		}
		if _, err := removeBranchMetadata(ctx, branchRoot, replaceMetadata, nil); err != nil {
			return nil, err
		}
	} else if err := requireAbsentTree(project, jobID); err != nil {
		return nil, err
	}
	if err := checkProject(project); err != nil {
		return nil, err
	}
	name := filepath.Base(branchRoot)
	metaName := name + enginepaths.JobMetaDirSuffix
	if err := project.Mkdir(name, 0o750); err != nil {
		return nil, classifyProvisionError(err)
	}
	identity, err := fspath.EntryIdentity(branchRoot)
	if err != nil {
		return nil, err
	}
	tree := verifiedTree{root: branchRoot, identity: identity}
	if purpose == newWorker {
		if err := project.Mkdir(metaName, 0o700); err != nil {
			return nil, errors.Join(classifyProvisionError(err), removeEmptySkeleton(m.stateRoot, project, tree, nil, nil))
		}
	}
	meta.Preparing = identity
	dir, err := workerplacement.OpenDirectory(project, metaName)
	if err != nil {
		return nil, errors.Join(classifyProvisionError(err), removeEmptySkeleton(m.stateRoot, project, tree, nil, nil))
	}
	defer func() { _ = dir.Close() }()
	if err := writeHeldMeta(dir, meta); err != nil {
		var firstRecord *os.Root
		if purpose == newWorker {
			firstRecord = dir
		}
		return nil, errors.Join(classifyProvisionError(err), removeEmptySkeleton(m.stateRoot, project, tree, nil, firstRecord))
	}
	// Create children only after the record identifies this preparation.
	binding := &Binding{ID: jobID, StateRoot: m.stateRoot, Root: branchRoot, preparing: identity}
	if err := tree.validate(); err != nil {
		return nil, err
	}
	if err := createBranchDirectories(project, name, layout.Roots); err != nil {
		if purpose == newWorker {
			// The reservation owner rolls back the whole unpublished binding.
			return binding, classifyProvisionError(err)
		}
		return nil, errors.Join(classifyProvisionError(err), binding.discardFailedCopy(context.WithoutCancel(ctx), m.stateRoot, project))
	}
	reportPreparation(ctx, PreparationProgress{Stage: "branch_created"})
	return binding, nil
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
