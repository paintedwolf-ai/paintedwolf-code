package workspace

import (
	"context"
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
// the last reference. The caller holds exclusive use or owns the preparation.
func (m *Manager) DestroyWorkerWorkspace(ctx context.Context, binding *Binding) error {
	if binding == nil || strings.TrimSpace(binding.Root) == "" {
		return nil
	}
	root := strings.TrimSpace(binding.Root)
	if err := branchVolumeAvailable(root); err != nil {
		return err
	}
	jobID := jobIDForBranch(root)
	if err := m.settleBranchRuntime(ctx, jobID, root, binding); err != nil {
		return &SettlementError{Err: err}
	}
	if err := RefuseMountedBranch(root); err != nil {
		return &SettlementError{Err: err}
	}
	proof, err := m.proveBranchStorage(ctx, jobID, root)
	if err != nil {
		return err
	}
	if binding.ReleaseReference != nil {
		last, err := binding.ReleaseReference(proof)
		if err != nil || !last {
			return err
		}
	}
	if err := removeReleasedTree(ctx, root, m); err != nil {
		return err
	}
	metadata, err := removeBranchMetadata(ctx, root, disposeMetadata, func() error {
		return m.releaseBranchRetention(ctx, proof)
	})
	if err != nil || metadata != metadataGone {
		return err
	}
	releaseBranchClaimState(root)
	removeBranchLocks(root)
	m.advanceIncarnation(root)
	return forgetPlacedBranch(ctx, m.stateRoot, root)
}

func (m *Manager) releaseBranchRuntime(ctx context.Context, binding *Binding, root, jobID string) error {
	mounted, err := m.settleMountedBranch(ctx, root, jobID, binding.View)
	if err != nil {
		return err
	}
	if mounted {
		m.forgetBranchViews(root)
		forgetSettledBranchClaim(root)
		return nil
	}
	settled, err := m.releaseBranchViews(ctx, root)
	if err != nil {
		return err
	}
	if binding.Adapter == nil || binding.View == nil || settled[binding.View.ViewID] {
		return nil
	}
	return releaseAdapterView(ctx, binding.Adapter, binding.View.ViewID)
}

// releaseBranchRetention drops what recovery retained for a worker whose branch is going away, for a
// result promoted or discarded. Collection removes only what nothing else still references.
func (m *Manager) releaseBranchRetention(ctx context.Context, proof *recovery.WorkingProof) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(m.branchRoot) == "" {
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
func (m *Manager) settleMountedBranch(ctx context.Context, branchRoot, jobID string, view *adapter.PreparedView) (bool, error) {
	services, err := m.layered() //nolint:contextcheck // The private Git store opens once for the engine.
	if err != nil {
		return false, err
	}
	branchClaimsMu.RLock()
	rec := branchClaimStates[filepath.Clean(branchRoot)]
	branchClaimsMu.RUnlock()
	bound := view != nil && rec.claimed != nil && rec.claimed.Prepared == view
	if rec.layered != nil && (rec.layered.services == services || bound) {
		return true, settleBranchLayeredView(ctx, branchRoot, rec.layered)
	}
	if !services.coordinator.SettlementUnresolved(jobID) {
		return false, nil
	}
	return true, services.coordinator.ReleaseWorkerView(ctx, jobID, services.retention)
}

func markSnapshotCompleteWithClaim(branchRoot string, choice WorkspaceStrategySelection, view *adapter.PreparedView, cv *claim.ClaimedView, hints []string) error {
	metaDir := enginepaths.MetaDirForBranchRoot(branchRoot)
	meta, err := LoadJobMeta(metaDir)
	if err != nil {
		return err
	}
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
	if cv != nil {
		meta.JournalPath = cv.Metadata.JournalPath
		if len(cv.Metadata.Checkpoints.ParentCheckpointIDs) > 0 {
			meta.ParentCheckpointIDs = append([]string(nil), cv.Metadata.Checkpoints.ParentCheckpointIDs...)
		}
	} else {
		recordBranchClaimState(branchRoot, nil, snapshotFromJobMeta(branchRoot, meta), nil)
	}
	return WriteJobMeta(metaDir, meta)
}

func snapshotFromJobMeta(branchRoot string, meta JobMeta) claim.WorkspaceStateSnapshot {
	roots := make([]claim.RootMappingRecord, 0, len(meta.Roots))
	for _, r := range meta.Roots {
		roots = append(roots, claim.RootMappingRecord{
			RootID: r.ID, Label: r.Label, SourcePath: r.Path, WorkspacePath: branchRoot, IsPrimary: r.IsPrimary,
		})
	}
	return claim.WorkspaceStateSnapshot{
		Identity:       claim.ClaimIdentity{WorkerID: jobIDForBranch(branchRoot), ViewID: meta.ViewID, SourceGeneration: uint64(max(meta.SourceGeneration, 0))},
		Readiness:      claim.StateReady,
		Adapter:        claim.AdapterMetadataFacts{AdapterID: meta.AdapterID, PreparationKind: meta.PreparationKind, SourceVisibility: meta.VisibilityMode, CopiedEntries: meta.CopiedEntries, CopiedBytes: meta.CopiedBytes, PendingGitInit: meta.PendingGitInit},
		SelectedRoots:  roots,
		FocusPathHints: append([]string(nil), meta.FocusPathHints...),
		Checkpoint:     claim.CheckpointStatus{State: claim.CheckpointNone},
	}
}

func (m *Manager) jobRoot(primaryDir, jobID string) string {
	return enginepaths.JobBranchDir(m.branchRoot, primaryDir, jobID)
}
