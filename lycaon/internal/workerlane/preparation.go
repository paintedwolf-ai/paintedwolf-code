package workerlane

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
)

// BranchCreator creates isolated views of the project or a sealed checkpoint.
type BranchCreator interface {
	CreateWorkerBranch(ctx context.Context, roots []projectroot.RootRef, activeRootID, viewID string) (*workspace.Binding, workspace.SandboxLayout, error)
	CreateStackedWorkerBranch(ctx context.Context, roots []projectroot.RootRef, activeRootID, viewID, parentCheckpointID string) (*workspace.Binding, workspace.SandboxLayout, error)
}

// Preparation names a new view and its source. Only the caller's publication
// lets another claim use it. A checkpoint has no provable trunk lineage.
type Preparation struct {
	ViewID       string
	ProjectID    string
	Roots        []projectroot.RootRef
	ActiveRootID string
	Checkpoint   string
	Snapshot     SourceSnapshotter
}

// Publish protects the view from reconciliation through the caller's commit.
// A failed commit leaves the tree to reconciliation, which reads references
// again before removal, including after a restart.
func (p Preparation) Publish(ctx context.Context, ws BranchCreator,
	discard func(context.Context, *workspace.Binding) error,
	record func(*workspace.Binding, workspace.SandboxLayout, *workspacebaseline.SourceSnapshot) error,
) error {
	release, err := workspace.AcquireBranchPreparation(ctx, p.ViewID)
	if err != nil {
		return err
	}
	defer release()
	var snap *workspacebaseline.SourceSnapshot
	if p.Checkpoint == "" && p.Snapshot != nil && strings.TrimSpace(p.ProjectID) != "" {
		snap, err = p.Snapshot(ctx, p.ProjectID)
		if err != nil {
			return fmt.Errorf("capture trunk snapshot: %w", err)
		}
	}
	var binding *workspace.Binding
	var layout workspace.SandboxLayout
	if p.Checkpoint == "" {
		binding, layout, err = ws.CreateWorkerBranch(ctx, p.Roots, p.ActiveRootID, p.ViewID)
	} else {
		binding, layout, err = ws.CreateStackedWorkerBranch(ctx, p.Roots, p.ActiveRootID, p.ViewID, p.Checkpoint)
	}
	if err != nil {
		return err
	}
	if binding == nil || strings.TrimSpace(binding.Root) == "" {
		return errors.New("no branch root")
	}
	// A failed publication can leave a completed copy with no binding.
	// Record only contents still proven against the project, while this
	// preparation excludes other claims. A later edit invalidates the proof.
	retain := func(cause error) error {
		if cause == nil {
			return nil
		}
		_, proofErr := workspace.InspectBranch(context.WithoutCancel(ctx), binding.Root, workspace.ReleaseSavedBranch, workspace.BranchEvidence{StateRoot: binding.StateRoot})
		return errors.Join(cause, proofErr)
	}
	if err := workspacebaseline.SaveBranchSourceSnapshot(binding.Root, snap); err != nil {
		return errors.Join(retain(fmt.Errorf("persist branch snapshot: %w", err)), discard(context.WithoutCancel(ctx), binding))
	}
	return retain(record(binding, layout, snap))
}
