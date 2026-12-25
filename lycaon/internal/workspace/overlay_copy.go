package workspace

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/claim"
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

// DestroyWorkerWorkspace takes the branch from everyone else, settles its runtime, keeps what only its
// tree holds, drops its retention, deletes it and forgets its placement. Any failure keeps the branch and
// its record, and reconciliation removes it later. A branch on an absent volume keeps its record until the
// volume returns.
func (m *Manager) DestroyWorkerWorkspace(ctx context.Context, binding *Binding) error {
	if binding == nil || strings.TrimSpace(binding.Root) == "" {
		return nil
	}
	hold, err := HoldBranch(ctx, binding.Root)
	if err != nil {
		return err
	}
	defer hold.Release()
	return m.destroyHeldBranch(ctx, hold, binding)
}

func (m *Manager) destroyHeldBranch(ctx context.Context, hold *BranchHold, binding *Binding) error {
	root, jobID := hold.Root(), hold.JobID()
	removal := branchRemoval{releases: true, recovered: binding.Recovered}
	if binding.Removal != nil {
		grounds, err := binding.Removal(ctx)
		if err != nil {
			return err
		}
		if grounds.InUse {
			return fmt.Errorf("%w: %s", ErrBranchInUse, jobID)
		}
		removal.unsealed, removal.decided = grounds.Unsealed, grounds.DecidedCheckpoint
	}
	// Settling first ends whatever could still write to the tree, so the tree that is judged is the one
	// that goes.
	settled, err := m.SettleBranchRuntime(ctx, root)
	if err != nil {
		return err
	}
	if err := removal.report(settled); err != nil {
		return err
	}
	if err := m.releaseBranchRuntime(binding, root, jobID); err != nil { //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
		return err
	}
	consent, err := m.workKeeper().keepUnheldWork(ctx, hold, removal) //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
	if err != nil {
		return err
	}
	if err := m.releaseBranchRetention(jobID); err != nil { //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
		return err
	}
	m.claims.forget(root)
	if err := consent.removeBranch(); err != nil {
		return err
	}
	m.advanceIncarnation(root)
	return forgetRemovedBranch(ctx, m.stateRoot, hold)
}

func (m *Manager) releaseBranchRuntime(binding *Binding, root, jobID string) error {
	mounted, err := m.settleMountedBranch(root, jobID)
	if err != nil {
		return err
	}
	if mounted {
		m.views.forget(root)
		return nil
	}
	settled, err := m.releaseBranchViews(root)
	if err != nil {
		return err
	}
	if binding.Adapter == nil || binding.View == nil || settled[binding.View.ViewID] {
		return nil
	}
	return releaseAdapterView(binding.Adapter, binding.View.ViewID)
}

// releaseBranchRetention drops what recovery retained for a worker whose branch is going away, for a
// result promoted or discarded. Collection removes only what nothing else still references.
func (m *Manager) releaseBranchRetention(jobID string) error {
	if strings.TrimSpace(m.branchRoot) == "" {
		return nil
	}
	services, err := m.layered()
	if err != nil {
		return err
	}
	return services.recovery.ReleaseWorkerResult(jobID)
}

// settleMountedBranch releases the branch's mounted view when it has one. On failure the caller must
// keep the branch and its metadata: the view is still in custody, and the directory may still be a mount.
func (m *Manager) settleMountedBranch(branchRoot, jobID string) (bool, error) {
	rec, ok := m.claims.of(branchRoot)
	if ok && rec.layered != nil {
		return true, settleBranchLayeredView(context.Background(), branchRoot, rec.layered)
	}
	if strings.TrimSpace(m.branchRoot) == "" {
		return false, nil
	}
	services, err := m.layered()
	if err != nil {
		return false, err
	}
	if !services.coordinator.SettlementUnresolved(jobID) {
		return false, nil
	}
	return true, services.coordinator.ReleaseWorkerView(context.Background(), jobID, services.retention)
}

func markSnapshotCompleteWithClaim(claims *branchClaims, branchRoot string, choice WorkspaceStrategySelection, view *adapter.PreparedView, cv *claim.ClaimedView, hints []string) error {
	metaDir := enginepaths.MetaDirForBranchRoot(branchRoot)
	meta, err := LoadJobMeta(metaDir)
	if err != nil {
		return err
	}
	cpFacts := choice.Facts
	if view != nil && view.Facts.AdapterID != "" {
		cpFacts = view.Facts
	}
	meta.FormatVersion, meta.SnapshotComplete = JobMetaFormatV2, true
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
		claims.record(branchRoot, branchClaimRecord{state: snapshotFromJobMeta(branchRoot, meta)})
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
	gitState := claim.GitInitInitialized
	if meta.PendingGitInit {
		gitState = claim.GitInitLazyPending
	}
	return claim.WorkspaceStateSnapshot{
		Identity:       claim.ClaimIdentity{WorkerID: jobIDForBranch(branchRoot), ViewID: meta.ViewID, SourceGeneration: uint64(max(meta.SourceGeneration, 0))},
		Readiness:      claim.StateReady,
		Adapter:        claim.AdapterMetadataFacts{AdapterID: meta.AdapterID, PreparationKind: meta.PreparationKind, SourceVisibility: meta.VisibilityMode, CopiedEntries: meta.CopiedEntries, CopiedBytes: meta.CopiedBytes, PendingGitInit: meta.PendingGitInit},
		SelectedRoots:  roots,
		FocusPathHints: append([]string(nil), meta.FocusPathHints...),
		GitInit:        gitState,
		Command:        claim.CommandIdle,
		Checkpoint:     claim.CheckpointStatus{State: claim.CheckpointNone},
	}
}

func (m *Manager) jobRoot(primaryDir, jobID string) string {
	return enginepaths.JobBranchDir(m.branchRoot, primaryDir, jobID)
}
