package orchestration

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkspaceBinder creates and destroys per-worker isolated workspace copies.
type WorkspaceBinder interface {
	CreateWorkerWorkspace(ctx context.Context, primaryDir string, name enginepaths.BranchName) (*workspace.Binding, error)
	DestroyWorkerWorkspace(ctx context.Context, binding *workspace.Binding) error
}

// ErrIsolationUnavailable refuses an isolated topology on an orchestrator
// without a WorkspaceBinder, before any batch is written.
var ErrIsolationUnavailable = errors.New("workspace_mode isolated requires a workspace binder")

func (o *OrchestratorImpl) ensureWorkspaceManager() error {
	if o == nil || o.workspaces == nil {
		return ErrIsolationUnavailable
	}
	return nil
}

func (o *OrchestratorImpl) bindUnitWorkspacesIfIsolated(
	ctx context.Context,
	spec TopologySpec,
	projectDir, batchID string,
	unitIDs []string,
) ([]*workspace.Binding, error) {
	if !TopologyRequiresIsolation(spec) {
		return nil, nil
	}
	if err := o.ensureWorkspaceManager(); err != nil {
		return nil, err
	}
	bindings := make([]*workspace.Binding, 0, len(unitIDs))
	for _, unitID := range unitIDs {
		unit, err := o.workers.GetUnit(ctx, batchID, unitID)
		if err != nil {
			o.destroyBindings(ctx, bindings)
			return nil, err
		}
		if unit.Status != api.LegStatusPending || unit.WorkspaceID != "" {
			continue
		}
		binding, err := o.workspaces.CreateWorkerWorkspace(ctx, projectDir, enginepaths.NameBranch(unitID, 0))
		if err != nil {
			o.destroyBindings(ctx, bindings)
			return nil, err
		}
		unit.WorkspaceRoot = binding.Root
		unit.WorkspaceID = string(binding.ID)
		if err := o.workers.UpdateUnit(ctx, batchID, *unit); err != nil {
			o.destroyBindings(ctx, append(bindings, binding))
			return nil, err
		}
		bindings = append(bindings, binding)
	}
	return bindings, nil
}

func (o *OrchestratorImpl) destroyBindings(ctx context.Context, bindings []*workspace.Binding) {
	if o == nil || o.workspaces == nil {
		return
	}
	for _, b := range bindings {
		_ = o.workspaces.DestroyWorkerWorkspace(context.WithoutCancel(ctx), b)
	}
}
