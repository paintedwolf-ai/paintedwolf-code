package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/claim"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/projectroot"
)

// CreateWorkerWorkspace creates a complete single-root branch.
func (m *Manager) CreateWorkerWorkspace(ctx context.Context, primaryDir, jobID string) (*Binding, error) {
	primary, err := absDir(primaryDir)
	if err != nil {
		return nil, err
	}
	roots := []projectroot.RootRef{{ID: projectroot.SingleRootID, Label: filepath.Base(primary), Path: primary, IsPrimary: true}}
	binding, _, err := m.CreateWorkerBranch(ctx, roots, projectroot.SingleRootID, jobID)
	return binding, err
}

// SettlementError leaves the folder and its references in custody.
type SettlementError struct{ Err error }

func (e *SettlementError) Error() string { return e.Err.Error() }
func (e *SettlementError) Unwrap() error { return e.Err }

// DestroyWorkerWorkspace settles recorded and live writers before giving up
// the last reference. It takes exclusive use before releasing the reference.
func (m *Manager) DestroyWorkerWorkspace(ctx context.Context, binding *Binding) (resultErr error) {
	var losses releaseLosses
	defer losses.finish(&resultErr)
	if binding == nil || strings.TrimSpace(binding.Root) == "" {
		return nil
	}
	root := binding.Root
	project, err := openBranchProject(m.placement.stateRoot, root, false)
	if errors.Is(err, os.ErrNotExist) && binding.ReleaseReference == nil {
		return forgetPlacedBranch(ctx, m.placement.stateRoot, root)
	}
	if err != nil {
		return err
	}
	defer func() { _ = project.Close() }()
	locks, err := tryBranchRemoval(project, root)
	if err != nil {
		return err
	}
	defer locks.close()
	metadata, err := m.releaseWorkerFiles(ctx, project, binding, &losses)
	if err != nil || metadata != metadataGone {
		return err
	}
	if err := locks.removeHeldLocks(); err != nil {
		return err
	}
	return forgetPlacedBranch(ctx, m.placement.stateRoot, root)
}

func (m *Manager) releaseWorkerFiles(ctx context.Context, project *os.Root, binding *Binding, losses *releaseLosses) (metadataResult, error) {
	result, err := releaseFolder(ctx, m.placement.stateRoot, project, m.PrepareFolderRelease, binding, losses)
	if err == nil && result == metadataGone {
		leave, err := holdFolder(context.WithoutCancel(ctx), binding.Root, soleUse)
		if err != nil {
			return result, err
		}
		defer leave()
		releaseBranchClaimState(binding.Root)
		m.advanceIncarnation(binding.Root)
	}
	return result, err
}

func (m *Manager) releaseBranchRuntime(ctx context.Context, binding *Binding, root, jobID string, losses *releaseLosses) error {
	leave, err := holdFolder(ctx, root, soleUse)
	if err != nil {
		return err
	}
	defer leave()
	mounted, err := m.settleMountedBranch(ctx, root, jobID, binding.View, losses)
	if err != nil {
		return err
	}
	if mounted {
		m.views.forget(root)
		forgetSettledBranchClaim(root)
		return nil
	}
	settled, err := m.views.release(ctx, root, m.services, losses)
	if err != nil {
		return err
	}
	if binding.Adapter == nil || binding.View == nil || settled[binding.View.ViewID] {
		return nil
	}
	return releaseAdapterView(ctx, binding.Adapter, binding.View.ViewID, losses)
}

// releaseBranchRetention drops what recovery retained for a worker whose branch is going away, for a
// result promoted or discarded. Collection removes only what nothing else still references.
func (m *Manager) releaseBranchRetention(ctx context.Context, proof *recovery.WorkingProof) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(m.placement.branchRoot) == "" {
		return nil
	}
	services, err := m.layered() //nolint:contextcheck // Private Git opens once for the engine.
	if err != nil {
		return err
	}
	return services.recovery.ReleaseWorkerResult(proof)
}

// settleMountedBranch releases the branch's mounted view when it has one. On failure the caller must
// keep the branch and its metadata: the view is still in custody, and the directory may still be a mount.
func (m *Manager) settleMountedBranch(ctx context.Context, branchRoot, jobID string, view *adapter.PreparedView, losses *releaseLosses) (bool, error) {
	services, err := m.layered() //nolint:contextcheck // The private Git store opens once for the engine.
	if err != nil {
		return false, err
	}
	branchClaimsMu.RLock()
	rec := branchClaimStates[filepath.Clean(branchRoot)]
	branchClaimsMu.RUnlock()
	bound := view != nil && rec.claimed != nil && rec.claimed.Prepared == view
	if rec.layered != nil && (rec.layered.services == services || bound) {
		return true, settleBranchLayeredView(ctx, branchRoot, rec.layered, losses)
	}
	if !services.coordinator.SettlementUnresolved(jobID) {
		return false, nil
	}
	receipt, err := services.coordinator.ReleaseWorkerView(ctx, jobID, services.retention)
	losses.record(receipt)
	return true, err
}

func (meta *JobMeta) markSnapshotCompleteWithClaim(choice WorkspaceStrategySelection, view *adapter.PreparedView, journal string, parents, hints []string) {
	cpFacts := choice.Facts
	if view != nil && view.Facts.AdapterID != "" {
		cpFacts = view.Facts
	}
	meta.FormatVersion = JobMetaFormatV2
	meta.finishSnapshot()
	meta.AdapterID, meta.PreparationKind = choice.AdapterID, choice.Facts.PreparationKind
	meta.VisibilityMode = choice.Facts.UntouchedSourceVisibility
	meta.SelectionReason, meta.DeclaredCost = choice.Selection.Reason, choice.Selection.DeclaredCost
	meta.PendingGitInit = choice.Facts.PreparationKind == adapter.PreparationMounted
	meta.SourceGeneration, meta.FocusPathHints, meta.AdapterFacts = 1, append([]string(nil), hints...), &cpFacts
	if view != nil {
		meta.ViewID, meta.PreparedViewID = view.ViewID, view.ViewID
		meta.CopiedEntries, meta.CopiedBytes = view.Materialize.Entries, view.Materialize.CopiedBytes
		if view.BackingDir != "" {
			meta.JournalPath = filepath.Join(view.BackingDir, "journal")
		}
	}
	if journal != "" {
		meta.JournalPath = journal
	}
	meta.ParentCheckpointIDs = append([]string(nil), parents...)
}

func snapshotFromJobMeta(branchRoot string, meta JobMeta) claim.WorkspaceStateSnapshot {
	roots := make([]claim.RootMappingRecord, 0, len(meta.Roots))
	for _, r := range meta.Roots {
		roots = append(roots, claim.RootMappingRecord{
			RootID: r.ID, Label: r.Label, SourcePath: r.Path, WorkspacePath: branchRoot, IsPrimary: r.IsPrimary,
		})
	}
	return claim.WorkspaceStateSnapshot{
		Identity:       claim.ClaimIdentity{WorkerID: BranchName(branchRoot), ViewID: meta.ViewID, SourceGeneration: uint64(max(meta.SourceGeneration, 0))},
		Readiness:      claim.StateReady,
		Adapter:        claim.AdapterMetadataFacts{AdapterID: meta.AdapterID, PreparationKind: meta.PreparationKind, SourceVisibility: meta.VisibilityMode, CopiedEntries: meta.CopiedEntries, CopiedBytes: meta.CopiedBytes, PendingGitInit: meta.PendingGitInit},
		SelectedRoots:  roots,
		FocusPathHints: append([]string(nil), meta.FocusPathHints...),
		Checkpoint:     claim.CheckpointStatus{State: claim.CheckpointNone},
	}
}

func (m *Manager) jobRoot(primaryDir, jobID string) string {
	return enginepaths.JobBranchDir(m.placement.branchRoot, primaryDir, jobID)
}
