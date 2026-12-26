package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/claim"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workerplacement"
)

// SandboxLayout describes how a worker branch maps project roots into the sandbox.
type SandboxLayout struct {
	Roots []projectroot.RootRef
}

func validateLayout(layout SandboxLayout) error {
	if len(layout.Roots) == 0 {
		return fmt.Errorf("sandbox layout roots required")
	}
	for i, root := range layout.Roots {
		if root.ID == "" || root.ID != strings.TrimSpace(root.ID) {
			return fmt.Errorf("sandbox layout root %d missing id", i)
		}
		if strings.TrimSpace(root.Path) == "" {
			return fmt.Errorf("sandbox layout root %d missing path", i)
		}
		if root.Label == "" || root.Label != strings.TrimSpace(root.Label) {
			return fmt.Errorf("sandbox layout root %q missing label", root.ID)
		}
		if len(layout.Roots) > 1 {
			if _, err := projectroot.BranchDirForID(root.ID); err != nil {
				return fmt.Errorf("sandbox layout root %q: %w", root.ID, err)
			}
		}
	}
	return nil
}

// CreateWorkerWorkspaceSelected narrows attached roots and subroots using an explicit WorkspaceSelection
// (keeping informational taskPathHints separate) before provisioning the worker workspace.
func (m *Manager) CreateWorkerWorkspaceSelected(
	ctx context.Context,
	roots []projectroot.RootRef,
	selection adapter.WorkspaceSelection,
	taskPathHints []string,
	activeRootID, jobID string,
) (*Binding, SandboxLayout, error) {
	ctx = WithWorkspaceSelection(ctx, selection, taskPathHints...)
	return m.CreateWorkerBranch(ctx, roots, activeRootID, jobID)
}

func applyWorkspaceSelectionToLayout(
	layout, sources SandboxLayout,
	selection adapter.WorkspaceSelection,
	activeRootID string,
) (SandboxLayout, SandboxLayout, string, error) {
	narrowedGrants, narrowedSources, err := ResolveDispatchWorkspaceSelection(sources.Roots, selection)
	if err != nil {
		return SandboxLayout{}, SandboxLayout{}, "", err
	}
	layoutByID := make(map[string]projectroot.RootRef, len(layout.Roots))
	for _, r := range layout.Roots {
		layoutByID[r.ID] = r
	}
	narrowedLayout := make([]projectroot.RootRef, 0, len(narrowedGrants))
	activeFound := false
	primaryID := ""
	for i, g := range narrowedGrants {
		lr := layoutByID[g.RootID]
		lr.IsPrimary = g.IsPrimary
		if g.Subroot != "" {
			lr.Path = filepath.Join(lr.Path, filepath.FromSlash(g.Subroot))
		}
		narrowedLayout = append(narrowedLayout, lr)
		if lr.ID == activeRootID {
			activeFound = true
		}
		if narrowedSources[i].IsPrimary {
			primaryID = narrowedSources[i].ID
		}
	}
	if !activeFound && primaryID != "" {
		activeRootID = primaryID
	}
	return SandboxLayout{Roots: narrowedLayout}, SandboxLayout{Roots: narrowedSources}, activeRootID, nil
}

// CreateWorkerBranch creates a worker's branch over live project roots.
func (m *Manager) CreateWorkerBranch(ctx context.Context, roots []projectroot.RootRef, activeRootID, jobID string) (*Binding, SandboxLayout, error) {
	return createWorkerWorkspaceFromSources(ctx, m, roots, roots, activeRootID, jobID, "")
}

// CreateWorkerWorkspaceFromSources prepares a view of sources under canonical root identities.
func (m *Manager) CreateWorkerWorkspaceFromSources(
	ctx context.Context,
	roots, sourceRoots []projectroot.RootRef,
	activeRootID, jobID string,
) (*Binding, SandboxLayout, error) {
	return createWorkerWorkspaceFromSources(ctx, m, roots, sourceRoots, activeRootID, jobID, "")
}

// CreateStackedWorkerBranch creates a worker's branch over live project roots and a parent's immutable
// checkpoint. Nothing reads the parent's working tree.
func (m *Manager) CreateStackedWorkerBranch(ctx context.Context, roots []projectroot.RootRef, activeRootID, jobID, parentCheckpointID string) (*Binding, SandboxLayout, error) {
	if strings.TrimSpace(parentCheckpointID) == "" {
		return nil, SandboxLayout{}, fmt.Errorf("stacked worker %q names no parent checkpoint", jobID)
	}
	return createWorkerWorkspaceFromSources(ctx, m, roots, roots, activeRootID, jobID, parentCheckpointID)
}

func createWorkerWorkspaceFromSources(
	ctx context.Context,
	m *Manager,
	roots, sourceRoots []projectroot.RootRef,
	activeRootID, jobID, parentCheckpointID string,
) (*Binding, SandboxLayout, error) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		jobID = uuid.NewString()
	}
	if !validBranchName(jobID) {
		return nil, SandboxLayout{}, ErrBranchInUse
	}
	layout, sources, keyPath, err := branchInputs(ctx, roots, sourceRoots, activeRootID)
	if err != nil {
		return nil, SandboxLayout{}, err
	}
	releasePrep, err := AcquireBranchPreparation(ctx, jobID)
	if err != nil {
		return nil, SandboxLayout{}, err
	}
	defer releasePrep()
	logicalRoot := m.jobRoot(keyPath, jobID)
	logical, err := acquireWorkspaceProvisionLock(ctx, m.stateRoot, logicalRoot)
	if err != nil {
		return nil, SandboxLayout{}, err
	}
	defer logical.close()
	if existing, err := m.occupiedBranch(logical.project, jobID, layout); err != nil {
		return nil, SandboxLayout{}, err
	} else if existing != nil {
		return existing, layout, nil
	}
	decision, err := m.decidePlacement(ctx, logicalRoot, layout.Roots, sources.Roots)
	if err != nil {
		return nil, SandboxLayout{}, errors.Join(classifyProvisionError(err), logical.removeCreated())
	}
	branchRoot := enginepaths.JobBranchDir(decision.Base, keyPath, jobID)
	binding, err := m.prepareReserved(ctx, logical, branchRoot, layout, sources, parentCheckpointID, decision)
	if err != nil {
		return nil, SandboxLayout{}, err
	}
	return binding, layout, nil
}

func (m *Manager) prepareReserved(ctx context.Context, logical *provisionLock, root string, layout, sources SandboxLayout, parentID string, decision workerplacement.Decision) (_ *Binding, err error) {
	jobID := filepath.Base(root)
	var physical *provisionLock
	var mirror *os.Root
	var binding *Binding
	defer func() {
		if err != nil {
			err = errors.Join(err, m.rollbackPreparation(context.WithoutCancel(ctx), decision, logical, physical, mirror, binding, jobID))
		}
		if mirror != nil {
			_ = mirror.Close()
		}
		if physical != nil && physical != logical {
			physical.close()
		}
	}()
	if err := workerplacement.AssertOutsideRoots(root, placementRoots(layout.Roots, sources.Roots)); err != nil {
		return nil, err
	}
	if decision.Folder == nil {
		physical = logical
	} else {
		physical, err = acquireWorkspaceProvisionLock(ctx, m.stateRoot, root)
		if err != nil {
			return nil, err
		}
		if err := requireAbsentTree(physical.project, jobID); err != nil {
			return nil, err
		}
		// Keep a layout at the logical address for backup on another device.
		name := jobID + enginepaths.JobMetaDirSuffix
		if err := logical.project.Mkdir(name, 0o700); err != nil {
			return nil, err
		}
		mirror, err = workerplacement.OpenDirectory(logical.project, name)
		if err != nil {
			return nil, err
		}
		if err := writeHeldMeta(mirror, jobMetaFromLayout(layout)); err != nil {
			return nil, err
		}
	}
	binding, err = m.createBranchSkeleton(ctx, physical.project, root, layout, jobID)
	if err != nil {
		return nil, err
	}
	binding.Preparation = placementPreparation(decision)
	if err := snapshotSourceRoots(ctx, m, physical.project, binding, sources.Roots, parentID, decision); err != nil {
		return nil, err
	}
	return binding, nil
}

func branchInputs(ctx context.Context, roots, sourceRoots []projectroot.RootRef, activeRootID string) (SandboxLayout, SandboxLayout, string, error) {
	if len(roots) == 0 {
		return SandboxLayout{}, SandboxLayout{}, "", fmt.Errorf("project roots required")
	}
	if len(sourceRoots) != len(roots) {
		return SandboxLayout{}, SandboxLayout{}, "", fmt.Errorf("workspace source roots do not match project roots")
	}
	layout := SandboxLayout{Roots: append([]projectroot.RootRef(nil), roots...)}
	sources := SandboxLayout{Roots: append([]projectroot.RootRef(nil), sourceRoots...)}
	for i := range layout.Roots {
		abs, err := absDir(layout.Roots[i].Path)
		if err != nil {
			return SandboxLayout{}, SandboxLayout{}, "", err
		}
		layout.Roots[i].Path = abs
		sourceAbs, err := absDir(sources.Roots[i].Path)
		if err != nil {
			return SandboxLayout{}, SandboxLayout{}, "", err
		}
		sources.Roots[i].Path = sourceAbs
		if layout.Roots[i].ID != sources.Roots[i].ID ||
			layout.Roots[i].Label != sources.Roots[i].Label ||
			layout.Roots[i].IsPrimary != sources.Roots[i].IsPrimary {
			return SandboxLayout{}, SandboxLayout{}, "", fmt.Errorf("workspace source root %d identity mismatch", i)
		}
	}
	if sel, _, ok := workspaceSelectionFromContext(ctx); ok {
		var selErr error
		layout, sources, activeRootID, selErr = applyWorkspaceSelectionToLayout(layout, sources, sel, activeRootID)
		if selErr != nil {
			return SandboxLayout{}, SandboxLayout{}, "", selErr
		}
	}
	if err := validateLayout(layout); err != nil {
		return SandboxLayout{}, SandboxLayout{}, "", err
	}
	if err := validateLayout(sources); err != nil {
		return SandboxLayout{}, SandboxLayout{}, "", err
	}
	keyPath, err := branchKeyPath(layout, activeRootID)
	return layout, sources, keyPath, err
}

func branchKeyPath(layout SandboxLayout, activeRootID string) (string, error) {
	if len(layout.Roots) == 1 {
		primary, err := projectroot.PrimaryRoot(layout.Roots)
		if err != nil {
			return "", err
		}
		return primary.Path, nil
	}
	active, err := projectroot.ActiveRoot(layout.Roots, activeRootID)
	if err != nil {
		return "", err
	}
	return active.Path, nil
}

func completeBranchMatchesLayout(got, want SandboxLayout) bool {
	if len(got.Roots) != len(want.Roots) {
		return false
	}
	for i := range want.Roots {
		if got.Roots[i].ID != want.Roots[i].ID || got.Roots[i].Label != want.Roots[i].Label ||
			got.Roots[i].IsPrimary != want.Roots[i].IsPrimary ||
			filepath.Clean(got.Roots[i].Path) != filepath.Clean(want.Roots[i].Path) {
			return false
		}
	}
	return true
}

// snapshotSourceRoots gives a worker its one provider. A copy that passes its budget has cleaned up
// after itself, so the rule runs again knowing that and moves on to the mount.
func snapshotSourceRoots(ctx context.Context, m *Manager, project *os.Root, binding *Binding, sources []projectroot.RootRef, parentCheckpointID string, decision workerplacement.Decision) error {
	services, err := m.layered() //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
	if err != nil {
		return err
	}
	grants := grantsForSources(sources)
	projectID := workspaceProjectFromContext(ctx, "")
	_, hints, _ := workspaceSelectionFromContext(ctx)
	var overrun *adapter.BudgetOverrunError
	for {
		reportPreparation(ctx, PreparationProgress{Stage: "probing"})
		choice, err := m.chooseWorkspaceAdapter(ctx, binding.Root, grants, projectID, decision, overrun, false)
		if err != nil {
			return classifyProvisionError(err)
		}
		binding.Selection, binding.Adapter = choice, choice.Adapter
		if choice.Facts.PreparationKind == adapter.PreparationMaterialized {
			reportPreparation(ctx, PreparationProgress{
				Strategy: preparationStrategy(choice.Selection), Stage: StageCostDeclared,
				TotalEntries: choice.Selection.DeclaredCost.Entries, TotalBytes: choice.Selection.DeclaredCost.UncloneableBytes,
				NotClonableReason: decision.Reason,
			})
		}

		var view *adapter.PreparedView
		var cv *claim.ClaimedView
		prepare := func(ctx context.Context, parents recovery.StackedParents) (*adapter.PreparedView, error) {
			if err := checkProject(project); err != nil {
				return nil, err
			}
			var prepErr error
			if choice.Facts.PreparationKind == adapter.PreparationMounted {
				view, cv, prepErr = prepareMountedWorkspaceView(ctx, m, binding, sources, choice, parents)
			} else {
				view, cv, prepErr = m.prepareMaterializedWorkspaceView(ctx, binding, sources, choice, parents)
			}
			return view, prepErr
		}
		if parentCheckpointID == "" {
			_, err = prepare(ctx, recovery.StackedParents{})
		} else {
			_, err = services.recovery.PrepareStackedWorkerView(ctx, recovery.StackedViewRequest{
				ChildWorkerID: binding.ID, ChildViewID: binding.ID, ProjectID: projectID,
				ParentCheckpointID: parentCheckpointID, AdapterID: choice.Adapter.ID(),
				Prepare: prepare,
				// The caller destroys a branch whose creation failed, which settles its views.
				Release: func(context.Context, *adapter.PreparedView) error { return nil },
			})
		}
		if errors.As(err, &overrun) && choice.CopyBudget != nil {
			if err := createBranchDirectories(project, binding.ID, sources); err != nil {
				return classifyProvisionError(err)
			}
			continue
		}
		if err != nil {
			return classifyProvisionError(err)
		}
		binding.View = view
		binding.Preparation.Materialized = view.Materialize
		reportPreparation(ctx, PreparationProgress{
			Strategy: preparationStrategy(choice.Selection), Stage: StageBranchPrepared,
			UnreadableEntries: view.Materialize.UnreadableEntries, NotClonableReason: decision.Reason,
		})
		m.recordBranchViews(binding.Root, choice, view)
		err = markSnapshotCompleteWithClaim(project, binding.Root, choice, view, cv, hints)
		if err == nil {
			m.advanceIncarnation(binding.Root)
		}
		parkIdleView(view)
		return err
	}
}

func createBranchDirectories(project *os.Root, name string, sources []projectroot.RootRef) error {
	if err := project.Mkdir(name, 0o750); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	tree, err := workerplacement.OpenDirectory(project, name)
	if err != nil {
		return err
	}
	defer func() { _ = tree.Close() }()
	if err := checkProject(project); err != nil {
		return err
	}
	if len(sources) == 1 {
		return nil
	}
	for _, source := range sources {
		dir, err := projectroot.BranchDirForID(source.ID)
		if err != nil {
			return err
		}
		if err := tree.MkdirAll(dir, 0o750); err != nil {
			return err
		}
	}
	return nil
}

// placementPreparation is what the placement decision contributes to a binding's preparation facts.
func placementPreparation(decision workerplacement.Decision) Preparation {
	out := Preparation{Clonable: decision.Clonable, NotClonableReason: decision.Reason}
	if decision.Folder != nil {
		out.PlacementFolder = decision.Folder.Path
	}
	return out
}

// BranchName is the name a branch's recovery records, view and retention go by: its folder's name.
// That is the job's id, or the lane's name when the folder outlives the jobs that ran in it.
func BranchName(branchRoot string) string { return filepath.Base(filepath.Clean(branchRoot)) }

// BranchRootRefs returns branch paths with canonical root identities.
func BranchRootRefs(branchRoot string) ([]projectroot.RootRef, error) {
	if clean, err := cleanBranchRoot(branchRoot); err != nil {
		return nil, err
	} else if layout, err := LoadBranchLayout(clean); err != nil {
		return nil, err
	} else {
		return branchRootPaths(clean, layout.Roots)
	}
}

// BranchRootAddresses maps recorded topology without requiring a materialized tree.
func BranchRootAddresses(branchRoot string) ([]projectroot.RootRef, error) {
	if clean, err := cleanBranchRoot(branchRoot); err != nil {
		return nil, err
	} else if roots, err := LoadBranchRoots(clean); err != nil {
		return nil, err
	} else {
		return branchRootPaths(clean, roots)
	}
}

func branchRootPaths(branchRoot string, source []projectroot.RootRef) ([]projectroot.RootRef, error) {
	roots := append([]projectroot.RootRef(nil), source...)
	if len(roots) == 1 {
		roots[0].Path = branchRoot
		return roots, nil
	}
	for i := range roots {
		dir, err := projectroot.BranchDirForID(roots[i].ID)
		if err != nil {
			return nil, err
		}
		roots[i].Path = filepath.Join(branchRoot, dir)
	}
	return roots, nil
}
